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
	hostReadAheadSz  = 256 * 1024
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
// with a lightweight 256 KiB sequential read-ahead buffer for full USB streaming speed.
type HostFilePool struct {
	files []*HostNode

	mu    sync.Mutex
	open  map[int]*poolEntry
	clock uint64

	// Single-chunk sequential read-ahead buffer (fast path for ISO / large file streaming)
	raFileIdx int
	raOff     int64
	raLen     int
	raBuf     []byte
}

type poolEntry struct {
	f        *os.File
	lastUsed uint64
}

func NewHostFilePool(files []*HostNode) *HostFilePool {
	return &HostFilePool{
		files:     files,
		open:      make(map[int]*poolEntry, hostPoolMaxOpen),
		raFileIdx: -1,
		raBuf:     make([]byte, hostReadAheadSz),
	}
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

	p.mu.Lock()
	defer p.mu.Unlock()

	done := 0
	for done < toRead {
		curOff := off + int64(done)
		rem := toRead - done

		// Hit in 256 KiB sequential read-ahead buffer?
		if p.raFileIdx == fileIdx && curOff >= p.raOff && curOff < p.raOff+int64(p.raLen) {
			inBuf := int(curOff - p.raOff)
			avail := p.raLen - inBuf
			take := rem
			if take > avail {
				take = avail
			}
			copy(dst[done:done+take], p.raBuf[inBuf:inBuf+take])
			done += take
			continue
		}

		f, err := p.getFileLocked(fileIdx)
		if err != nil {
			if os.IsNotExist(err) {
				clear(dst[done:toRead])
				break
			}
			return done, err
		}

		// Large direct read (>= 128 KiB): read straight into caller buffer without double copy
		if rem >= hostReadAheadSz/2 {
			n, rerr := f.ReadAt(dst[done:done+rem], curOff)
			if rerr != nil && rerr != io.EOF {
				return done + n, rerr
			}
			if n < rem {
				clear(dst[done+n : done+rem])
			}
			done += rem
			break
		}

		// Small/medium read: refill 256 KiB aligned read-ahead chunk
		chunkOff := curOff &^ 4095
		want := hostReadAheadSz
		if chunkOff+int64(want) > fileSize {
			want = int(fileSize - chunkOff)
		}
		n, rerr := f.ReadAt(p.raBuf[:want], chunkOff)
		if rerr != nil && rerr != io.EOF {
			return done, rerr
		}
		if n <= 0 {
			clear(dst[done:toRead])
			break
		}
		p.raFileIdx = fileIdx
		p.raOff = chunkOff
		p.raLen = n
	}

	return len(dst), nil
}

func (p *HostFilePool) RenamePath(oldPath, newPath string) {
	oldClean := filepath.Clean(oldPath)
	newClean := filepath.Clean(newPath)
	p.mu.Lock()
	defer p.mu.Unlock()
	for idx, n := range p.files {
		if filepath.Clean(n.HostPath) == oldClean {
			n.HostPath = newClean
			if e, ok := p.open[idx]; ok {
				_ = e.f.Close()
				delete(p.open, idx)
			}
			if p.raFileIdx == idx {
				p.raFileIdx = -1
				p.raLen = 0
			}
		}
	}
}

func (p *HostFilePool) InvalidatePath(hostPath string) {
	clean := filepath.Clean(hostPath)
	p.mu.Lock()
	defer p.mu.Unlock()
	for idx, n := range p.files {
		if filepath.Clean(n.HostPath) == clean {
			if e, ok := p.open[idx]; ok {
				_ = e.f.Close()
				delete(p.open, idx)
			}
			if p.raFileIdx == idx {
				p.raFileIdx = -1
				p.raLen = 0
			}
		}
	}
}

func (p *HostFilePool) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	for k, e := range p.open {
		_ = e.f.Close()
		delete(p.open, k)
	}
	p.raFileIdx = -1
	p.raLen = 0
	return nil
}
