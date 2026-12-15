package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// ==================== Host Directory Tree & Zero-Copy File Pool ====================
//
// Scans any local Android directory into an immutable in-memory directory tree
// (preserving exact 64-bit file sizes, Unicode names, and modification timestamps)
// and serves zero-copy random ReadAt via a bounded 16-FD LRU file descriptor pool
// with 256 KiB chunk read-ahead so folders with thousands of files or 10+ GiB ISOs
// stream smoothly with minimal RAM and open file descriptors.

const (
	hostMaxDepth     = 32
	hostPoolMaxOpen  = 16
	hostSlabBytes    = 1024 * 1024 // 1 MiB per slab (aligned to USB 3.0 bulk chunks)
	hostSlabCount    = 8           // 8 * 1 MiB = 8 MiB async sequential prefetch cache
)

type HostNode struct {
	Name     string
	HostPath string
	IsDir    bool
	Size     int64
	ModTime  time.Time
	FileIdx  int // index into HostTree.Files (for regular files)
	Children []*HostNode
}

type HostTree struct {
	RootPath    string
	VolumeLabel string
	Root        *HostNode
	Files       []*HostNode // all regular files indexed by FileIdx
	FileCount   int
	DirCount    int
	TotalBytes  int64
	MaxFileSize int64
}

func shouldSkipHostEntry(name string) bool {
	if name == "" || name == "." || name == ".." {
		return true
	}
	switch name {
	case ".Trash", ".Trashes", ".thumbnails", ".Spotlight-V100", ".fseventsd",
		".TemporaryItems", ".DS_Store", "lost+found", "System Volume Information":
		return true
	}
	return false
}

func sanitizeHostName(name string) string {
	// FAT32 / exFAT forbids: \ / : * ? " < > | and ASCII < 0x20
	var b strings.Builder
	b.Grow(len(name))
	for _, r := range name {
		if r < 0x20 || strings.ContainsRune(`\/:*?"<>|`, r) {
			b.WriteByte('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.TrimRight(b.String(), " .")
	if out == "" {
		return "unnamed"
	}
	return out
}

// ScanHostDir recursively scans dirPath into a deterministic HostTree suitable for
// zero-copy Virtual FAT32, Virtual exFAT, or Virtual Ventoy synthesis.
func ScanHostDir(dirPath string) (*HostTree, error) {
	cleanPath := filepath.Clean(dirPath)
	st, err := os.Stat(cleanPath)
	if err != nil {
		return nil, fmt.Errorf("stat folder %s: %w", cleanPath, err)
	}
	if !st.IsDir() {
		return nil, fmt.Errorf("path is not a directory: %s", cleanPath)
	}

	base := filepath.Base(cleanPath)
	if base == "" || base == "/" || base == "." {
		base = "GHOSTPORT"
	}

	tree := &HostTree{
		RootPath:    cleanPath,
		VolumeLabel: base,
		Root: &HostNode{
			Name:     "",
			HostPath: cleanPath,
			IsDir:    true,
			ModTime:  st.ModTime(),
			FileIdx:  -1,
		},
	}

	var walk func(parent *HostNode, depth int) error
	walk = func(parent *HostNode, depth int) error {
		if depth > hostMaxDepth {
			return nil
		}
		entries, err := os.ReadDir(parent.HostPath)
		if err != nil {
			if depth == 0 {
				return fmt.Errorf("read folder %s: %w", parent.HostPath, err)
			}
			// Skip unreadable nested subdirectories gracefully
			return nil
		}

		sort.Slice(entries, func(i, j int) bool {
			return strings.ToLower(entries[i].Name()) < strings.ToLower(entries[j].Name())
		})

		seenNames := make(map[string]int, len(entries))
		for _, de := range entries {
			rawName := de.Name()
			if shouldSkipHostEntry(rawName) {
				continue
			}
			full := filepath.Join(parent.HostPath, rawName)
			// Use Lstat to avoid symlink loops; follow regular file symlinks if target is regular
			linfo, err := os.Lstat(full)
			if err != nil {
				continue
			}
			mode := linfo.Mode()
			isDir := false
			var info os.FileInfo = linfo
			if mode&os.ModeSymlink != 0 {
				tinfo, err := os.Stat(full)
				if err != nil || tinfo.IsDir() || !tinfo.Mode().IsRegular() {
					// Never follow directory symlinks (prevents infinite cycles)
					continue
				}
				info = tinfo
			} else if mode.IsDir() {
				isDir = true
			} else if !mode.IsRegular() {
				continue
			}

			name := sanitizeHostName(rawName)
			lower := strings.ToLower(name)
			if cnt := seenNames[lower]; cnt > 0 {
				ext := filepath.Ext(name)
				stem := strings.TrimSuffix(name, ext)
				name = fmt.Sprintf("%s_%d%s", stem, cnt+1, ext)
				lower = strings.ToLower(name)
			}
			seenNames[lower]++

			if isDir {
				node := &HostNode{
					Name:     name,
					HostPath: full,
					IsDir:    true,
					ModTime:  info.ModTime(),
					FileIdx:  -1,
				}
				tree.DirCount++
				parent.Children = append(parent.Children, node)
				if err := walk(node, depth+1); err != nil {
					return err
				}
			} else {
				sz := info.Size()
				if sz < 0 {
					sz = 0
				}
				fIdx := len(tree.Files)
				node := &HostNode{
					Name:     name,
					HostPath: full,
					IsDir:    false,
					Size:     sz,
					ModTime:  info.ModTime(),
					FileIdx:  fIdx,
				}
				tree.Files = append(tree.Files, node)
				tree.FileCount++
				tree.TotalBytes += sz
				if sz > tree.MaxFileSize {
					tree.MaxFileSize = sz
				}
				parent.Children = append(parent.Children, node)
			}
		}
		return nil
	}

	if err := walk(tree.Root, 0); err != nil {
		return nil, err
	}
	return tree, nil
}

// HostFilePool provides bounded-FD zero-copy ReadAt across all files in a HostTree
// with an 8 MiB (8 x 1 MiB) LRU slab cache and background sequential prefetch goroutine
// so USB 3.0 reads hit hot RAM without stalling on UFS flash I/O.
type HostFilePool struct {
	files []*HostNode

	mu      sync.Mutex
	loadMu  sync.Mutex
	loadBuf []byte
	open    map[int]*poolEntry
	clock   uint64
	invGen  uint64
	slabs   []hostCacheSlab

	prefetchStarted bool
	prefetchC       chan hostPrefetchReq
	closed          bool
	wg              sync.WaitGroup
}

type poolEntry struct {
	f        *os.File
	lastUsed uint64
}

type hostCacheSlab struct {
	fileIdx int
	slabIdx int64
	valid   int
	lastUse uint64
	data    []byte
}

type hostPrefetchReq struct {
	fileIdx int
	slabIdx int64
}

func NewHostFilePool(files []*HostNode) *HostFilePool {
	slabs := make([]hostCacheSlab, hostSlabCount)
	for i := range slabs {
		slabs[i].fileIdx = -1
		slabs[i].slabIdx = -1
	}
	return &HostFilePool{
		files: files,
		open:  make(map[int]*poolEntry, hostPoolMaxOpen),
		slabs: slabs,
	}
}

func (p *HostFilePool) findSlabLocked(fileIdx int, slabIdx int64) int {
	for i := range p.slabs {
		if p.slabs[i].fileIdx == fileIdx && p.slabs[i].slabIdx == slabIdx {
			return i
		}
	}
	return -1
}

func (p *HostFilePool) pickVictimLocked() int {
	best := 0
	for i := range p.slabs {
		if p.slabs[i].fileIdx < 0 {
			return i
		}
		if p.slabs[i].lastUse < p.slabs[best].lastUse {
			best = i
		}
	}
	return best
}

func (p *HostFilePool) invalidateFileSlabsLocked(fileIdx int) {
	p.invGen++
	for i := range p.slabs {
		if p.slabs[i].fileIdx == fileIdx {
			p.slabs[i].fileIdx = -1
			p.slabs[i].slabIdx = -1
			p.slabs[i].valid = 0
		}
	}
}

func (p *HostFilePool) triggerPrefetchLocked(fileIdx int, nextSlab int64) {
	if p.closed || fileIdx < 0 || fileIdx >= len(p.files) {
		return
	}
	if nextSlab*hostSlabBytes >= p.files[fileIdx].Size {
		return
	}
	if !p.prefetchStarted {
		p.prefetchStarted = true
		p.prefetchC = make(chan hostPrefetchReq, 8)
		p.wg.Add(1)
		go p.prefetchLoop()
	}
	select {
	case p.prefetchC <- hostPrefetchReq{fileIdx: fileIdx, slabIdx: nextSlab}:
	default:
	}
}

func (p *HostFilePool) prefetchLoop() {
	defer p.wg.Done()
	for req := range p.prefetchC {
		if req.fileIdx < 0 || req.fileIdx >= len(p.files) {
			continue
		}
		fSize := p.files[req.fileIdx].Size
		// Prefetch 3 slabs (3 MiB) ahead for full USB 3.0 SuperSpeed streaming
		for delta := int64(0); delta < 3; delta++ {
			target := req.slabIdx + delta
			if target*hostSlabBytes >= fSize {
				break
			}
			p.mu.Lock()
			if p.closed {
				p.mu.Unlock()
				return
			}
			exists := p.findSlabLocked(req.fileIdx, target) >= 0
			p.mu.Unlock()
			if exists {
				continue
			}
			_, _ = p.loadSlab(req.fileIdx, target)
		}
	}
}

func readFileExactOrEOF(f *os.File, buf []byte, off int64) (int, error) {
	done := 0
	for done < len(buf) {
		n, err := f.ReadAt(buf[done:], off+int64(done))
		done += n
		if err != nil {
			if err == io.EOF {
				break
			}
			return done, err
		}
		if n == 0 {
			break
		}
	}
	return done, nil
}

func (p *HostFilePool) loadSlab(fileIdx int, slabIdx int64) (int, error) {
	if fileIdx < 0 || fileIdx >= len(p.files) {
		return -1, fmt.Errorf("invalid host file index %d", fileIdx)
	}
	fileSize := p.files[fileIdx].Size
	off := slabIdx * hostSlabBytes
	if off >= fileSize {
		return -1, nil
	}
	want := hostSlabBytes
	if rem := fileSize - off; rem < int64(want) {
		want = int(rem)
	}

	p.loadMu.Lock()
	defer p.loadMu.Unlock()

	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return -1, os.ErrClosed
	}
	if slot := p.findSlabLocked(fileIdx, slabIdx); slot >= 0 {
		p.clock++
		p.slabs[slot].lastUse = p.clock
		p.mu.Unlock()
		return slot, nil
	}
	genBefore := p.invGen
	f, err := p.getFileLocked(fileIdx)
	p.mu.Unlock()
	if err != nil {
		return -1, err
	}

	if p.loadBuf == nil {
		p.loadBuf = make([]byte, hostSlabBytes)
	}
	n, rerr := readFileExactOrEOF(f, p.loadBuf[:want], off)
	if rerr != nil {
		return -1, rerr
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return -1, os.ErrClosed
	}
	if p.invGen != genBefore {
		return -1, nil
	}
	if slot := p.findSlabLocked(fileIdx, slabIdx); slot >= 0 {
		p.clock++
		p.slabs[slot].lastUse = p.clock
		return slot, nil
	}
	slot := p.pickVictimLocked()
	if p.slabs[slot].data == nil {
		p.slabs[slot].data = make([]byte, hostSlabBytes)
	}
	if n < hostSlabBytes {
		clear(p.loadBuf[n:])
	}
	// Zero-copy swap between loadBuf and victim slab buffer
	p.slabs[slot].data, p.loadBuf = p.loadBuf, p.slabs[slot].data
	p.clock++
	p.slabs[slot].fileIdx = fileIdx
	p.slabs[slot].slabIdx = slabIdx
	p.slabs[slot].valid = n
	p.slabs[slot].lastUse = p.clock
	return slot, nil
}

func (p *HostFilePool) getFileLocked(fileIdx int) (*os.File, error) {
	if fileIdx < 0 || fileIdx >= len(p.files) {
		return nil, fmt.Errorf("invalid host file index %d", fileIdx)
	}
	p.clock++
	if e, ok := p.open[fileIdx]; ok {
		e.lastUsed = p.clock
		return e.f, nil
	}
	if len(p.open) >= hostPoolMaxOpen {
		var victimIdx int
		var oldest uint64 = ^uint64(0)
		for k, v := range p.open {
			if v.lastUsed < oldest {
				oldest = v.lastUsed
				victimIdx = k
			}
		}
		_ = p.open[victimIdx].f.Close()
		delete(p.open, victimIdx)
	}
	f, err := os.Open(p.files[fileIdx].HostPath)
	if err != nil {
		return nil, err
	}
	p.open[fileIdx] = &poolEntry{f: f, lastUsed: p.clock}
	return f, nil
}

// ReadFileAt reads len(dst) bytes from fileIdx at offset off, zero-padding past EOF
// (matching cluster tail padding required by FAT32 and exFAT).
func (p *HostFilePool) ReadFileAt(fileIdx int, dst []byte, off int64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if fileIdx < 0 || fileIdx >= len(p.files) {
		clear(dst)
		return len(dst), nil
	}
	fileSize := p.files[fileIdx].Size
	if off >= fileSize {
		clear(dst)
		return len(dst), nil
	}

	readEnd := off + int64(len(dst))
	toRead := len(dst)
	if readEnd > fileSize {
		toRead = int(fileSize - off)
		clear(dst[toRead:])
	}

	done := 0
	for done < toRead {
		curOff := off + int64(done)
		rem := toRead - done
		slabIdx := curOff / hostSlabBytes
		inSlab := int(curOff % hostSlabBytes)
		take := rem
		if maxInSlab := hostSlabBytes - inSlab; take > maxInSlab {
			take = maxInSlab
		}

		// Fast path: hit in 8 MiB async-prefetched slab cache
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return done, os.ErrClosed
		}
		if slot := p.findSlabLocked(fileIdx, slabIdx); slot >= 0 {
			p.clock++
			p.slabs[slot].lastUse = p.clock
			copy(dst[done:done+take], p.slabs[slot].data[inSlab:inSlab+take])
			if inSlab+take >= hostSlabBytes/2 {
				p.triggerPrefetchLocked(fileIdx, slabIdx+1)
			}
			p.mu.Unlock()
			done += take
			continue
		}
		p.mu.Unlock()

		// Cache miss: load 1 MiB slab outside mu, then copy & trigger async prefetch
		if _, err := p.loadSlab(fileIdx, slabIdx); err != nil {
			if os.IsNotExist(err) {
				clear(dst[done:toRead])
				break
			}
			return done, err
		}

		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			return done, os.ErrClosed
		}
		if slot := p.findSlabLocked(fileIdx, slabIdx); slot >= 0 {
			p.clock++
			p.slabs[slot].lastUse = p.clock
			copy(dst[done:done+take], p.slabs[slot].data[inSlab:inSlab+take])
			p.triggerPrefetchLocked(fileIdx, slabIdx+1)
			p.mu.Unlock()
			done += take
			continue
		}
		p.mu.Unlock()

		// Concurrent invalidation race: fallback to direct read under loadMu
		p.loadMu.Lock()
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			p.loadMu.Unlock()
			return done, os.ErrClosed
		}
		f, ferr := p.getFileLocked(fileIdx)
		p.mu.Unlock()
		if ferr != nil {
			p.loadMu.Unlock()
			if os.IsNotExist(ferr) {
				clear(dst[done:toRead])
				break
			}
			return done, ferr
		}
		n, rerr := readFileExactOrEOF(f, dst[done:done+take], curOff)
		p.loadMu.Unlock()
		if rerr != nil {
			return done + n, rerr
		}
		if n < take {
			clear(dst[done+n : done+take])
		}
		done += take
	}

	return len(dst), nil
}

func (p *HostFilePool) RenamePath(oldPath, newPath string) {
	oldClean := filepath.Clean(oldPath)
	newClean := filepath.Clean(newPath)
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	for idx, n := range p.files {
		if filepath.Clean(n.HostPath) == oldClean {
			n.HostPath = newClean
			if e, ok := p.open[idx]; ok {
				_ = e.f.Close()
				delete(p.open, idx)
			}
			p.invalidateFileSlabsLocked(idx)
		}
	}
}

func (p *HostFilePool) InvalidatePath(hostPath string) {
	clean := filepath.Clean(hostPath)
	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	for idx, n := range p.files {
		if filepath.Clean(n.HostPath) == clean {
			if e, ok := p.open[idx]; ok {
				_ = e.f.Close()
				delete(p.open, idx)
			}
			p.invalidateFileSlabsLocked(idx)
		}
	}
}

func (p *HostFilePool) Close() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	if p.prefetchStarted {
		close(p.prefetchC)
	}
	p.mu.Unlock()
	p.wg.Wait()

	p.loadMu.Lock()
	defer p.loadMu.Unlock()
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, e := range p.open {
		_ = e.f.Close()
		delete(p.open, k)
	}
	for i := range p.slabs {
		p.slabs[i].fileIdx = -1
		p.slabs[i].slabIdx = -1
		p.slabs[i].valid = 0
		p.slabs[i].data = nil
	}
	p.loadBuf = nil
	return nil
}
