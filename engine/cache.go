package main

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"
)

// BlockBackend abstracts a virtual block storage device exposed as a SCSI LUN.
// Implementations include raw disk/DVD files (with read-ahead cache) and
// zero-copy ISO -> Virtual FAT32 USB-HDD synthesizers.
type BlockBackend interface {
	BlockSize() uint32
	NumBlocks() uint64
	TotalBytes() int64
	ReadOnly() bool
	IsOptical() bool
	ModeName() string
	ReadAt(buf []byte, off int64) (int, error)
	WriteAt(buf []byte, off int64) (int, error)
	Sync() error
	Close() error
}

// ==================== 8 MiB Sequential Read-Ahead Slab Cache ====================

const (
	cacheSlabBytes = 1024 * 1024 // 1 MiB per slab (aligned to USB 3.0 bulk chunks)
	cacheSlabCount = 8           // 8 * 1 MiB = 8 MiB total RAM
)

type cacheSlab struct {
	slabIdx int64 // -1 if unused
	valid   int   // valid bytes in data (<= cacheSlabBytes)
	lastUse uint64
	data    []byte
}

// CachedFileBackend wraps a backing image file with an 8 MiB slab cache and
// asynchronous sequential prefetch goroutine so ancient BIOS single-command
// loops (like Dell OptiPlex 390 SMM USB) hit hot RAM in < 0.05 ms.
type CachedFileBackend struct {
	file      *os.File
	fd        int
	fileSize  int64
	blockSize uint32
	numBlocks uint64
	ro        bool
	optical   bool
	modeName  string

	mu        sync.Mutex
	loadMu    sync.Mutex
	loadBuf   []byte
	slabs     []cacheSlab
	clock     uint64
	writeGen  uint64
	prefetchC chan int64
	closed    bool
	wg        sync.WaitGroup
}

func NewCachedFileBackend(path string, blockSize uint32, ro, optical bool, modeName string) (*CachedFileBackend, error) {
	flags := os.O_RDONLY
	if !ro {
		flags = os.O_RDWR
	}
	f, err := os.OpenFile(path, flags, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, fmt.Errorf("stat %s: %w", path, err)
	}
	sz := st.Size()
	if sz < 512 {
		_ = f.Close()
		return nil, fmt.Errorf("image too small (%d bytes): %s", sz, path)
	}
	slabs := make([]cacheSlab, cacheSlabCount)
	for i := range slabs {
		slabs[i].slabIdx = -1
		slabs[i].data = make([]byte, cacheSlabBytes)
	}
	numBlocks := uint64((sz + int64(blockSize) - 1) / int64(blockSize))
	b := &CachedFileBackend{
		file:      f,
		fd:        int(f.Fd()),
		fileSize:  sz,
		blockSize: blockSize,
		numBlocks: numBlocks,
		ro:        ro,
		optical:   optical,
		modeName:  modeName,
		loadBuf:   make([]byte, cacheSlabBytes),
		slabs:     slabs,
		prefetchC: make(chan int64, 8),
	}
	b.wg.Add(1)
	go b.prefetchLoop()
	return b, nil
}

func (b *CachedFileBackend) BlockSize() uint32 { return b.blockSize }
func (b *CachedFileBackend) NumBlocks() uint64 { return b.numBlocks }
func (b *CachedFileBackend) TotalBytes() int64 { return b.fileSize }
func (b *CachedFileBackend) ReadOnly() bool    { return b.ro }
func (b *CachedFileBackend) IsOptical() bool   { return b.optical }
func (b *CachedFileBackend) ModeName() string  { return b.modeName }

func (b *CachedFileBackend) prefetchLoop() {
	defer b.wg.Done()
	for idx := range b.prefetchC {
		// Prefetch idx..idx+2 (3 MiB ahead) to keep USB 3.0 bulk reads 100% RAM-resident
		for delta := int64(0); delta < 3; delta++ {
			target := idx + delta
			off := target * cacheSlabBytes
			if off >= b.fileSize {
				break
			}
			b.mu.Lock()
			if b.closed {
				b.mu.Unlock()
				return
			}
			exists := b.findSlabLocked(target) >= 0
			b.mu.Unlock()
			if exists {
				continue
			}
			_, _ = b.loadSlab(target)
		}
	}
}

func (b *CachedFileBackend) triggerPrefetch(nextSlab int64) {
	if nextSlab*cacheSlabBytes >= b.fileSize {
		return
	}
	select {
	case b.prefetchC <- nextSlab:
	default:
	}
}

func (b *CachedFileBackend) findSlabLocked(slabIdx int64) int {
	for i := range b.slabs {
		if b.slabs[i].slabIdx == slabIdx {
			return i
		}
	}
	return -1
}

func (b *CachedFileBackend) pickVictimLocked() int {
	best := 0
	for i := range b.slabs {
		if b.slabs[i].slabIdx < 0 {
			return i
		}
		if b.slabs[i].lastUse < b.slabs[best].lastUse {
			best = i
		}
	}
	return best
}

func (b *CachedFileBackend) loadSlab(slabIdx int64) (int, error) {
	off := slabIdx * cacheSlabBytes
	want := cacheSlabBytes
	if off >= b.fileSize {
		return -1, nil
	}
	if rem := b.fileSize - off; rem < int64(want) {
		want = int(rem)
	}
	b.loadMu.Lock()
	defer b.loadMu.Unlock()

	// Re-check under mu in case another goroutine (or prefetcher) already loaded this slab
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return -1, os.ErrClosed
	}
	if slot := b.findSlabLocked(slabIdx); slot >= 0 {
		b.clock++
		b.slabs[slot].lastUse = b.clock
		b.mu.Unlock()
		return slot, nil
	}
	genBefore := b.writeGen
	b.mu.Unlock()

	tmp := b.loadBuf[:want]
	n, err := preadExactOrEOF(b.fd, tmp, off)
	if err != nil {
		return -1, err
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return -1, os.ErrClosed
	}
	if b.writeGen != genBefore {
		return -1, nil
	}
	if slot := b.findSlabLocked(slabIdx); slot >= 0 {
		b.clock++
		b.slabs[slot].lastUse = b.clock
		return slot, nil
	}
	slot := b.pickVictimLocked()
	if n < cacheSlabBytes {
		clear(b.loadBuf[n:])
	}
	// Zero-copy swap between loadBuf and victim slab buffer
	b.slabs[slot].data, b.loadBuf = b.loadBuf, b.slabs[slot].data
	b.clock++
	b.slabs[slot].slabIdx = slabIdx
	b.slabs[slot].valid = n
	b.slabs[slot].lastUse = b.clock
	return slot, nil
}

func (b *CachedFileBackend) ReadAt(buf []byte, off int64) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, fmt.Errorf("negative read offset %d", off)
	}
	if off >= b.fileSize {
		clear(buf)
		return len(buf), nil
	}

	total := len(buf)
	done := 0
	for done < total {
		curOff := off + int64(done)
		if curOff >= b.fileSize {
			clear(buf[done:])
			return total, nil
		}
		slabIdx := curOff / cacheSlabBytes
		inSlab := int(curOff % cacheSlabBytes)
		chunk := total - done
		if maxInSlab := cacheSlabBytes - inSlab; chunk > maxInSlab {
			chunk = maxInSlab
		}

		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return done, os.ErrClosed
		}
		slot := b.findSlabLocked(slabIdx)
		if slot >= 0 {
			b.clock++
			b.slabs[slot].lastUse = b.clock
			copy(buf[done:done+chunk], b.slabs[slot].data[inSlab:inSlab+chunk])
			b.mu.Unlock()
			done += chunk
			if inSlab+chunk >= cacheSlabBytes/2 {
				b.triggerPrefetch(slabIdx + 1)
			}
			continue
		}
		b.mu.Unlock()

		// Cache miss: load slab (outside lock during disk I/O), then copy
		if _, err := b.loadSlab(slabIdx); err != nil {
			// Fallback to direct pread if slab load failed unexpectedly
			n, perr := preadFill(b.fd, buf[done:done+chunk], curOff, b.fileSize)
			if perr != nil {
				return done, perr
			}
			done += n
			continue
		}
		b.mu.Lock()
		if b.closed {
			b.mu.Unlock()
			return done, os.ErrClosed
		}
		slot = b.findSlabLocked(slabIdx)
		if slot >= 0 {
			b.clock++
			b.slabs[slot].lastUse = b.clock
			copy(buf[done:done+chunk], b.slabs[slot].data[inSlab:inSlab+chunk])
			b.mu.Unlock()
			done += chunk
			b.triggerPrefetch(slabIdx + 1)
		} else {
			b.mu.Unlock()
			n, perr := preadFill(b.fd, buf[done:done+chunk], curOff, b.fileSize)
			if perr != nil {
				return done, perr
			}
			done += n
		}
	}
	return total, nil
}

func (b *CachedFileBackend) WriteAt(buf []byte, off int64) (int, error) {
	if b.ro {
		return 0, syscall.EROFS
	}
	if len(buf) == 0 {
		return 0, nil
	}
	done := 0
	for done < len(buf) {
		n, err := syscall.Pwrite(b.fd, buf[done:], off+int64(done))
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return done, err
		}
		if n <= 0 {
			return done, fmt.Errorf("short pwrite at %d", off+int64(done))
		}
		done += n
	}

	// Keep slab cache strictly coherent with writes
	firstSlab := off / cacheSlabBytes
	lastSlab := (off + int64(len(buf)) - 1) / cacheSlabBytes
	b.mu.Lock()
	b.writeGen++
	for s := firstSlab; s <= lastSlab; s++ {
		if slot := b.findSlabLocked(s); slot >= 0 {
			b.slabs[slot].slabIdx = -1
		}
	}
	b.mu.Unlock()
	return done, nil
}

func (b *CachedFileBackend) Sync() error {
	if b.ro {
		return nil
	}
	return b.file.Sync()
}

func (b *CachedFileBackend) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	close(b.prefetchC)
	b.mu.Unlock()
	b.wg.Wait()
	return b.file.Close()
}

func preadExactOrEOF(fd int, buf []byte, off int64) (int, error) {
	done := 0
	for done < len(buf) {
		n, err := syscall.Pread(fd, buf[done:], off+int64(done))
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return done, err
		}
		if n == 0 {
			break
		}
		done += n
	}
	return done, nil
}

func preadFill(fd int, buf []byte, off int64, fileSize int64) (int, error) {
	if off >= fileSize {
		clear(buf)
		return len(buf), nil
	}
	want := len(buf)
	avail := want
	if off+int64(want) > fileSize {
		avail = int(fileSize - off)
	}
	n, err := preadExactOrEOF(fd, buf[:avail], off)
	if err != nil {
		return 0, err
	}
	if n < want {
		clear(buf[n:])
	}
	return want, nil
}
