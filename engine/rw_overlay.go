package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ==================== Disk-Backed Sparse CoW Block Overlay ====================
//
// Provides full POSIX-consistent random ReadAt / WriteAt over any read-only virtual
// BlockBackend (Virtual FAT32 or Virtual exFAT):
//   - 4 KiB page granularity backed by a single sparse temporary file (zero OOM even on GB writes!)
//   - Untouched regions pass straight through zero-copy to the base backend
//   - Tracks per-page monotonic write sequence numbers so the host-folder committer knows
//     EXACTLY which files/clusters were modified since the last flush
//   - Supports zero-copy rebinding of full 4 KiB pages to freshly committed host files,
//     immediately recycling temporary CoW disk slots while keeping virtual block contents identical!

const (
	cowPageSize     = 4096
	cowRebindMaxFds = 16
	rwIdleDebounce  = 1500 * time.Millisecond
)

type reboundExtent struct {
	VirtStart int64  // page-aligned virtual disk byte start
	VirtEnd   int64  // page-aligned virtual disk byte end (exclusive)
	HostPath  string // committed real file path on Android/host
	FileOff   int64  // starting byte offset inside HostPath
}

type cowPageMeta struct {
	slotOff  int64  // byte offset inside cowFile
	writeSeq uint64 // dirtySeq at last write
}

type SparseBlockOverlay struct {
	base     BlockBackend
	mu       sync.RWMutex
	pages    map[int64]cowPageMeta
	freeSlot []int64
	nextSlot int64
	cowFile  *os.File
	cowPath  string
	rebinds  []reboundExtent // strictly sorted by VirtStart, non-overlapping
	rebindFd map[string]*os.File
	dirtySeq uint64
}

func chooseCowDir() string {
	// Prefer /data/adb/ghostport/.cow on Android (same spacious /data partition, hidden from MediaScanner)
	const androidBase = "/data/adb/ghostport"
	if st, err := os.Stat(androidBase); err == nil && st.IsDir() {
		d := filepath.Join(androidBase, ".cow")
		if err := os.MkdirAll(d, 0700); err == nil {
			return d
		}
	}
	return os.TempDir()
}

func NewSparseBlockOverlay(base BlockBackend) (*SparseBlockOverlay, error) {
	cowDir := chooseCowDir()
	f, err := os.CreateTemp(cowDir, ".gp-cow-*.bin")
	if err != nil {
		f, err = os.CreateTemp("", ".gp-cow-*.bin")
		if err != nil {
			return nil, fmt.Errorf("create CoW overlay temp file: %w", err)
		}
	}
	return &SparseBlockOverlay{
		base:     base,
		pages:    make(map[int64]cowPageMeta, 1024),
		cowFile:  f,
		cowPath:  f.Name(),
		rebindFd: make(map[string]*os.File, cowRebindMaxFds),
	}, nil
}

func (o *SparseBlockOverlay) DirtySeq() uint64 {
	o.mu.RLock()
	seq := o.dirtySeq
	o.mu.RUnlock()
	return seq
}

// MaxWriteSeqInRange returns the highest writeSeq among all 4 KiB pages overlapping [startByte, endByte).
func (o *SparseBlockOverlay) MaxWriteSeqInRange(startByte, endByte int64) uint64 {
	if endByte <= startByte {
		return 0
	}
	p0 := startByte / cowPageSize
	p1 := (endByte - 1) / cowPageSize
	o.mu.RLock()
	defer o.mu.RUnlock()
	var maxSeq uint64
	for p := p0; p <= p1; p++ {
		if m, ok := o.pages[p]; ok && m.writeSeq > maxSeq {
			maxSeq = m.writeSeq
		}
	}
	return maxSeq
}

// readCleanRangeLocked reads [off, off+len(dst)) from rebinds + base (ignoring o.pages).
// Caller MUST hold o.mu (RLock or Lock).
func (o *SparseBlockOverlay) readCleanRangeLocked(dst []byte, off int64) error {
	done := 0
	for done < len(dst) {
		cur := off + int64(done)
		rem := len(dst) - done

		// Binary search first reboundExtent with VirtEnd > cur
		idx := sort.Search(len(o.rebinds), func(i int) bool { return o.rebinds[i].VirtEnd > cur })
		if idx < len(o.rebinds) && cur >= o.rebinds[idx].VirtStart {
			ext := o.rebinds[idx]
			chunk := rem
			if avail := ext.VirtEnd - cur; int64(chunk) > avail {
				chunk = int(avail)
			}
			f, err := o.openRebindFileLocked(ext.HostPath)
			if err != nil {
				if os.IsNotExist(err) {
					clear(dst[done : done+chunk])
					done += chunk
					continue
				}
				return err
			}
			n, rerr := f.ReadAt(dst[done:done+chunk], ext.FileOff+(cur-ext.VirtStart))
			if rerr != nil && rerr != io.EOF {
				return rerr
			}
			if n < chunk {
				clear(dst[done+n : done+chunk])
			}
			done += chunk
			continue
		}

		// Clean range up to next reboundExtent (or end of dst) -> direct zero-copy base.ReadAt!
		chunk := rem
		if idx < len(o.rebinds) {
			if gap := o.rebinds[idx].VirtStart - cur; gap < int64(chunk) {
				chunk = int(gap)
			}
		}
		if _, err := o.base.ReadAt(dst[done:done+chunk], cur); err != nil {
			return err
		}
		done += chunk
	}
	return nil
}

func (o *SparseBlockOverlay) openRebindFileLocked(hostPath string) (*os.File, error) {
	if f, ok := o.rebindFd[hostPath]; ok {
		return f, nil
	}
	if len(o.rebindFd) >= cowRebindMaxFds {
		for k, f := range o.rebindFd {
			_ = f.Close()
			delete(o.rebindFd, k)
			break
		}
	}
	f, err := os.Open(hostPath)
	if err != nil {
		return nil, err
	}
	o.rebindFd[hostPath] = f
	return f, nil
}

func (o *SparseBlockOverlay) ReadAt(dst []byte, off int64) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, fmt.Errorf("negative overlay read offset %d", off)
	}
	total := o.base.TotalBytes()
	if off >= total {
		clear(dst)
		return len(dst), nil
	}

	o.mu.RLock()
	defer o.mu.RUnlock()

	// Fast path: when no CoW pages or rebinds exist, forward straight to base backend
	// with zero per-4KiB map lookup overhead.
	if len(o.pages) == 0 && len(o.rebinds) == 0 {
		n, err := o.base.ReadAt(dst, off)
		if err != nil {
			return n, err
		}
		if n < len(dst) {
			clear(dst[n:])
		}
		return len(dst), nil
	}

	done := 0
	for done < len(dst) {
		cur := off + int64(done)
		if cur >= total {
			clear(dst[done:])
			return len(dst), nil
		}
		pageIdx := cur / cowPageSize
		inPage := int(cur % cowPageSize)
		rem := len(dst) - done

		if meta, dirty := o.pages[pageIdx]; dirty {
			chunk := cowPageSize - inPage
			if chunk > rem {
				chunk = rem
			}
			if cur+int64(chunk) > total {
				chunk = int(total - cur)
			}
			n, err := o.cowFile.ReadAt(dst[done:done+chunk], meta.slotOff+int64(inPage))
			if err != nil && err != io.EOF {
				return done + n, err
			}
			if n < chunk {
				clear(dst[done+n : done+chunk])
			}
			done += chunk
			continue
		}

		// Coalesce contiguous clean pages for full zero-copy throughput!
		runEnd := cur + int64(rem)
		if runEnd > total {
			runEnd = total
		}
		endPage := (runEnd - 1) / cowPageSize
		cleanEnd := runEnd
		for p := pageIdx + 1; p <= endPage; p++ {
			if _, dirty := o.pages[p]; dirty {
				cleanEnd = p * cowPageSize
				break
			}
		}
		chunk := int(cleanEnd - cur)
		if err := o.readCleanRangeLocked(dst[done:done+chunk], cur); err != nil {
			return done, err
		}
		done += chunk
	}
	return len(dst), nil
}

func (o *SparseBlockOverlay) WriteAt(src []byte, off int64) (int, error) {
	if len(src) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, fmt.Errorf("negative overlay write offset %d", off)
	}
	total := o.base.TotalBytes()
	if off >= total {
		return 0, syscall.ENOSPC
	}

	o.mu.Lock()
	defer o.mu.Unlock()

	o.dirtySeq++
	seq := o.dirtySeq
	var pageBuf [cowPageSize]byte

	done := 0
	for done < len(src) {
		cur := off + int64(done)
		if cur >= total {
			break
		}
		pageIdx := cur / cowPageSize
		inPage := int(cur % cowPageSize)

		// Batch fast path 1: contiguous run of >= 2 new full 4 KiB pages into a single pwrite syscall
		if inPage == 0 && len(src)-done >= cowPageSize && len(o.freeSlot) == 0 {
			maxPages := (len(src) - done) / cowPageSize
			if remTotal := int((total - cur) / cowPageSize); remTotal < maxPages {
				maxPages = remTotal
			}
			runPages := 0
			for runPages < maxPages {
				if _, exists := o.pages[pageIdx+int64(runPages)]; exists {
					break
				}
				runPages++
			}
			if runPages >= 2 {
				runBytes := runPages * cowPageSize
				baseSlot := o.nextSlot
				if _, err := o.cowFile.WriteAt(src[done:done+runBytes], baseSlot); err != nil {
					return done, err
				}
				o.nextSlot += int64(runBytes)
				for i := 0; i < runPages; i++ {
					o.pages[pageIdx+int64(i)] = cowPageMeta{
						slotOff:  baseSlot + int64(i)*cowPageSize,
						writeSeq: seq,
					}
				}
				done += runBytes
				continue
			}
		}

		// Batch fast path 2: contiguous run of >= 2 existing full 4 KiB pages stored contiguously in CoW file
		if inPage == 0 && len(src)-done >= cowPageSize {
			if firstMeta, exists := o.pages[pageIdx]; exists {
				maxPages := (len(src) - done) / cowPageSize
				if remTotal := int((total - cur) / cowPageSize); remTotal < maxPages {
					maxPages = remTotal
				}
				runPages := 1
				for runPages < maxPages {
					m, ok := o.pages[pageIdx+int64(runPages)]
					if !ok || m.slotOff != firstMeta.slotOff+int64(runPages)*cowPageSize {
						break
					}
					runPages++
				}
				if runPages >= 2 {
					runBytes := runPages * cowPageSize
					if _, err := o.cowFile.WriteAt(src[done:done+runBytes], firstMeta.slotOff); err != nil {
						return done, err
					}
					for i := 0; i < runPages; i++ {
						p := pageIdx + int64(i)
						m := o.pages[p]
						m.writeSeq = seq
						o.pages[p] = m
					}
					done += runBytes
					continue
				}
			}
		}

		chunk := cowPageSize - inPage
		if rem := len(src) - done; chunk > rem {
			chunk = rem
		}
		if cur+int64(chunk) > total {
			chunk = int(total - cur)
		}

		meta, exists := o.pages[pageIdx]
		if !exists {
			var slot int64
			if n := len(o.freeSlot); n > 0 {
				slot = o.freeSlot[n-1]
				o.freeSlot = o.freeSlot[:n-1]
			} else {
				slot = o.nextSlot
				o.nextSlot += cowPageSize
			}
			if inPage == 0 && chunk == cowPageSize {
				// Full 4 KiB page overwrite -> zero read-modify-write!
				if _, err := o.cowFile.WriteAt(src[done:done+cowPageSize], slot); err != nil {
					return done, err
				}
			} else {
				pageBase := pageIdx * cowPageSize
				readLen := cowPageSize
				if pageBase+int64(readLen) > total {
					readLen = int(total - pageBase)
					clear(pageBuf[readLen:])
				}
				if err := o.readCleanRangeLocked(pageBuf[:readLen], pageBase); err != nil {
					return done, err
				}
				copy(pageBuf[inPage:inPage+chunk], src[done:done+chunk])
				if _, err := o.cowFile.WriteAt(pageBuf[:], slot); err != nil {
					return done, err
				}
			}
			o.pages[pageIdx] = cowPageMeta{slotOff: slot, writeSeq: seq}
		} else {
			if _, err := o.cowFile.WriteAt(src[done:done+chunk], meta.slotOff+int64(inPage)); err != nil {
				return done, err
			}
			meta.writeSeq = seq
			o.pages[pageIdx] = meta
		}
		done += chunk
	}
	return done, nil
}

// RebindFullPages replaces page-aligned committed ranges [virtStart, virtEnd) with zero-copy reads
// from hostPath starting at fileOff, recycling their temporary CoW slots immediately!
// Only drops a page if its writeSeq <= expectedSeq (never discards concurrent newer writes).
func (o *SparseBlockOverlay) RebindFullPages(virtStart, virtEnd int64, hostPath string, fileOff int64, expectedSeq uint64) {
	if virtEnd <= virtStart || virtStart%cowPageSize != 0 || virtEnd%cowPageSize != 0 {
		return
	}
	cleanPath := filepath.Clean(hostPath)
	o.mu.Lock()
	defer o.mu.Unlock()

	if o.dirtySeq != expectedSeq {
		// Concurrent write happened during commit; skip rebinding to stay 100% safe!
		return
	}
	p0 := virtStart / cowPageSize
	p1 := (virtEnd / cowPageSize) - 1
	for p := p0; p <= p1; p++ {
		if m, ok := o.pages[p]; ok {
			o.freeSlot = append(o.freeSlot, m.slotOff)
			delete(o.pages, p)
		}
	}
	// Replace any overlapping older rebind extents cleanly
	next := make([]reboundExtent, 0, len(o.rebinds)+1)
	for _, r := range o.rebinds {
		if r.VirtEnd <= virtStart || r.VirtStart >= virtEnd {
			next = append(next, r)
			continue
		}
		if r.VirtStart < virtStart {
			left := r
			left.VirtEnd = virtStart
			next = append(next, left)
		}
		if r.VirtEnd > virtEnd {
			right := r
			right.FileOff += virtEnd - r.VirtStart
			right.VirtStart = virtEnd
			next = append(next, right)
		}
	}
	next = append(next, reboundExtent{
		VirtStart: virtStart,
		VirtEnd:   virtEnd,
		HostPath:  cleanPath,
		FileOff:   fileOff,
	})
	sort.Slice(next, func(i, j int) bool { return next[i].VirtStart < next[j].VirtStart })
	o.rebinds = next
}

func (o *SparseBlockOverlay) InvalidateHostPath(hostPath string) {
	cleanPath := filepath.Clean(hostPath)
	o.mu.Lock()
	defer o.mu.Unlock()
	if f, ok := o.rebindFd[cleanPath]; ok {
		_ = f.Close()
		delete(o.rebindFd, cleanPath)
	}
}

func (o *SparseBlockOverlay) RenameHostPath(oldPath, newPath string) {
	oldClean := filepath.Clean(oldPath)
	newClean := filepath.Clean(newPath)
	o.mu.Lock()
	defer o.mu.Unlock()
	if f, ok := o.rebindFd[oldClean]; ok {
		_ = f.Close()
		delete(o.rebindFd, oldClean)
	}
	for i := range o.rebinds {
		if o.rebinds[i].HostPath == oldClean {
			o.rebinds[i].HostPath = newClean
		}
	}
}

func (o *SparseBlockOverlay) DropRebindsForPath(hostPath string) {
	cleanPath := filepath.Clean(hostPath)
	o.mu.Lock()
	defer o.mu.Unlock()
	if f, ok := o.rebindFd[cleanPath]; ok {
		_ = f.Close()
		delete(o.rebindFd, cleanPath)
	}
	kept := o.rebinds[:0]
	for _, r := range o.rebinds {
		if r.HostPath != cleanPath {
			kept = append(kept, r)
		}
	}
	o.rebinds = kept
}

func (o *SparseBlockOverlay) Close() error {
	o.mu.Lock()
	for k, f := range o.rebindFd {
		_ = f.Close()
		delete(o.rebindFd, k)
	}
	cowF := o.cowFile
	cowP := o.cowPath
	o.cowFile = nil
	o.mu.Unlock()

	if cowF != nil {
		_ = cowF.Close()
	}
	if cowP != "" {
		_ = os.Remove(cowP)
	}
	return nil
}

// ==================== Free Space Sizing & Android Permission Sync ====================

// calcWritableFreeBytes computes safe virtual free space headroom based on actual host filesystem free space.
func calcWritableFreeBytes(dirPath string, maxCapBytes int64) int64 {
	var st syscall.Statfs_t
	if err := syscall.Statfs(dirPath, &st); err != nil {
		return 256 * 1024 * 1024 // safe 256 MiB fallback
	}
	avail := uint64(st.Bavail) * uint64(st.Bsize)
	const reserveBytes = 512 * 1024 * 1024 // always preserve >= 512 MiB on phone storage
	var free int64
	if avail > reserveBytes {
		free = int64(avail - reserveBytes)
	} else {
		free = int64(avail / 2)
	}
	if free > maxCapBytes {
		free = maxCapBytes
	}
	if free < 64*1024*1024 {
		free = 64 * 1024 * 1024
	}
	return free
}

type hostOwnerInfo struct {
	valid bool
	uid   int
	gid   int
}

func detectHostOwner(dirPath string) hostOwnerInfo {
	if os.Geteuid() != 0 {
		return hostOwnerInfo{}
	}
	var st syscall.Stat_t
	if err := syscall.Stat(dirPath, &st); err != nil {
		return hostOwnerInfo{}
	}
	return hostOwnerInfo{valid: true, uid: int(st.Uid), gid: int(st.Gid)}
}

func (h hostOwnerInfo) apply(path string, isDir bool) {
	if isDir {
		_ = os.Chmod(path, 0775)
	} else {
		_ = os.Chmod(path, 0664)
	}
	if h.valid {
		_ = os.Chown(path, h.uid, h.gid)
	}
}

// ==================== Transaction-Safe Host Folder Sync Engine ====================

type virtFsEntry struct {
	RelPath      string    // clean slash-separated relative path e.g. "docs/hello.txt"
	IsDir        bool
	Size         uint64
	ModTime      time.Time
	FirstClus    uint32
	Clusters     []uint32  // full verified cluster chain (contiguous or FAT-followed)
	MaxWriteSeq  uint64    // max CoW writeSeq across all clusters of this file
	Incomplete   bool      // true if cluster chain doesn't yet cover Size (mid-write!)
}

type syncedEntryState struct {
	RelPath       string
	IsDir         bool
	Size          uint64
	FirstClus     uint32
	LastWriteSeq  uint64
	InitialClus   uint32 // non-zero if file existed at startup (enables zero-copy rename!)
}

type virtTreeParser func(overlay *SparseBlockOverlay) (map[string]*virtFsEntry, error)
type virtClusterByteOffset func(clus uint32) int64

func isHostSyncIgnoredPath(relPath string) bool {
	parts := strings.Split(relPath, "/")
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." {
			return true
		}
		if strings.HasPrefix(seg, "._") {
			return true // macOS AppleDouble resource fork
		}
		if strings.HasPrefix(seg, ".gp_sync") {
			return true
		}
		if shouldSkipHostEntry(seg) || strings.EqualFold(seg, "$RECYCLE.BIN") {
			return true
		}
	}
	return false
}

// WritableVirtualBackend wraps any read-only Virtual FAT32 / Virtual exFAT backend with a
// disk-backed SparseBlockOverlay and an optional transaction-safe host-folder write-back committer.
type WritableVirtualBackend struct {
	base         BlockBackend
	overlay      *SparseBlockOverlay
	hostPool     *HostFilePool // optional (non-nil for host folder write-back modes)
	modeDesc     string
	rootDir      string // empty for ephemeral ISO CoW; non-empty for host folder write-back
	owner        hostOwnerInfo
	clusterBytes int64
	clusToByte   virtClusterByteOffset
	parser       virtTreeParser

	syncMu     sync.Mutex
	synced     map[string]*syncedEntryState // key: strings.ToLower(relPath)
	lastSeq    uint64
	closed     bool

	timerMu    sync.Mutex
	idleTimer  *time.Timer
}

func NewEphemeralWritableBackend(base BlockBackend, modeDesc string) (*WritableVirtualBackend, error) {
	ov, err := NewSparseBlockOverlay(base)
	if err != nil {
		return nil, err
	}
	return &WritableVirtualBackend{
		base:     base,
		overlay:  ov,
		modeDesc: modeDesc,
	}, nil
}

func NewFolderWritableBackend(
	base BlockBackend,
	hostTree *HostTree,
	hostPool *HostFilePool,
	modeDesc string,
	clusterBytes int64,
	clusToByte virtClusterByteOffset,
	parser virtTreeParser,
	initialFileClus map[string]uint32,
) (*WritableVirtualBackend, error) {
	ov, err := NewSparseBlockOverlay(base)
	if err != nil {
		return nil, err
	}

	synced := make(map[string]*syncedEntryState, hostTree.FileCount+hostTree.DirCount)
	var seed func(n *HostNode, prefix string)
	seed = func(n *HostNode, prefix string) {
		for _, ch := range n.Children {
			rel := ch.Name
			if prefix != "" {
				rel = prefix + "/" + ch.Name
			}
			key := strings.ToLower(rel)
			if ch.IsDir {
				synced[key] = &syncedEntryState{
					RelPath: rel,
					IsDir:   true,
				}
				seed(ch, rel)
			} else {
				fc := initialFileClus[key]
				synced[key] = &syncedEntryState{
					RelPath:     rel,
					IsDir:       false,
					Size:        uint64(ch.Size),
					FirstClus:   fc,
					InitialClus: fc,
				}
			}
		}
	}
	seed(hostTree.Root, "")

	return &WritableVirtualBackend{
		base:         base,
		overlay:      ov,
		hostPool:     hostPool,
		modeDesc:     modeDesc,
		rootDir:      filepath.Clean(hostTree.RootPath),
		owner:        detectHostOwner(hostTree.RootPath),
		clusterBytes: clusterBytes,
		clusToByte:   clusToByte,
		parser:       parser,
		synced:       synced,
	}, nil
}

func (w *WritableVirtualBackend) BlockSize() uint32 { return w.base.BlockSize() }
func (w *WritableVirtualBackend) NumBlocks() uint64 { return w.base.NumBlocks() }
func (w *WritableVirtualBackend) TotalBytes() int64 { return w.base.TotalBytes() }
func (w *WritableVirtualBackend) ReadOnly() bool    { return false }
func (w *WritableVirtualBackend) IsOptical() bool   { return false }
func (w *WritableVirtualBackend) ModeName() string  { return w.modeDesc }

func (w *WritableVirtualBackend) ReadAt(buf []byte, off int64) (int, error) {
	return w.overlay.ReadAt(buf, off)
}

func (w *WritableVirtualBackend) WriteAt(buf []byte, off int64) (int, error) {
	n, err := w.overlay.WriteAt(buf, off)
	if err == nil && w.rootDir != "" && w.parser != nil {
		w.scheduleIdleSync()
	}
	return n, err
}

func (w *WritableVirtualBackend) scheduleIdleSync() {
	w.timerMu.Lock()
	defer w.timerMu.Unlock()
	if w.idleTimer != nil {
		w.idleTimer.Reset(rwIdleDebounce)
		return
	}
	w.idleTimer = time.AfterFunc(rwIdleDebounce, func() {
		_ = w.syncToHost(false)
	})
}

func (w *WritableVirtualBackend) stopIdleTimer() {
	w.timerMu.Lock()
	if w.idleTimer != nil {
		w.idleTimer.Stop()
		w.idleTimer = nil
	}
	w.timerMu.Unlock()
}

func (w *WritableVirtualBackend) Sync() error {
	w.stopIdleTimer()
	if w.rootDir == "" || w.parser == nil {
		return nil
	}
	return w.syncToHost(true)
}

func (w *WritableVirtualBackend) Close() error {
	w.stopIdleTimer()
	if w.rootDir != "" && w.parser != nil {
		if err := w.syncToHost(true); err != nil {
			log.Printf("[rw-sync] final flush warning for %s: %v", w.rootDir, err)
		}
	}
	w.syncMu.Lock()
	w.closed = true
	w.syncMu.Unlock()

	ovErr := w.overlay.Close()
	baseErr := w.base.Close()
	if ovErr != nil {
		return ovErr
	}
	return baseErr
}

func (w *WritableVirtualBackend) safeHostPath(relPath string) (string, error) {
	cleanRel := filepath.FromSlash(relPath)
	if filepath.IsAbs(cleanRel) || strings.HasPrefix(cleanRel, "..") {
		return "", fmt.Errorf("unsafe relative path %q", relPath)
	}
	full := filepath.Clean(filepath.Join(w.rootDir, cleanRel))
	if full != w.rootDir && !strings.HasPrefix(full, w.rootDir+string(os.PathSeparator)) {
		return "", fmt.Errorf("path escapes root %q", relPath)
	}
	return full, nil
}

func (w *WritableVirtualBackend) syncToHost(force bool) error {
	w.syncMu.Lock()
	defer w.syncMu.Unlock()
	if w.closed {
		return nil
	}

	seqBefore := w.overlay.DirtySeq()
	if seqBefore == w.lastSeq {
		return nil
	}

	curr, err := w.parser(w.overlay)
	if err != nil {
		if force {
			log.Printf("[rw-sync] parse skipped for %s: %v", w.rootDir, err)
		}
		return err
	}

	// If a new USB write landed while we were parsing, defer debounce flush cleanly
	if !force && w.overlay.DirtySeq() != seqBefore {
		return nil
	}

	// Filter OS junk entries (.Spotlight-V100, .DS_Store, ._*, etc.)
	cleanCurr := make(map[string]*virtFsEntry, len(curr))
	for k, e := range curr {
		if isHostSyncIgnoredPath(e.RelPath) {
			continue
		}
		cleanCurr[k] = e
	}

	// 1. Create missing directories (shallowest first)
	var dirs []*virtFsEntry
	var files []*virtFsEntry
	for _, e := range cleanCurr {
		if e.IsDir {
			dirs = append(dirs, e)
		} else {
			files = append(files, e)
		}
	}
	sort.Slice(dirs, func(i, j int) bool {
		return strings.Count(dirs[i].RelPath, "/") < strings.Count(dirs[j].RelPath, "/")
	})
	for _, d := range dirs {
		key := strings.ToLower(d.RelPath)
		hostPath, err := w.safeHostPath(d.RelPath)
		if err != nil {
			continue
		}
		prev, existed := w.synced[key]
		if !existed {
			if err := os.MkdirAll(hostPath, 0775); err != nil {
				log.Printf("[rw-sync] mkdir %s: %v", hostPath, err)
				continue
			}
			w.owner.apply(hostPath, true)
			w.synced[key] = &syncedEntryState{RelPath: d.RelPath, IsDir: true}
		} else if prev.RelPath != d.RelPath {
			if oldPath, oerr := w.safeHostPath(prev.RelPath); oerr == nil {
				_ = os.Rename(oldPath, hostPath)
			}
			prev.RelPath = d.RelPath
		}
	}

	// 2. Zero-copy rename detection: disappeared untouched file with matching FirstClus & Size
	disappearedByClus := make(map[uint32]string)
	for oldKey, oldSt := range w.synced {
		if oldSt.IsDir || oldSt.FirstClus < 2 {
			continue
		}
		if _, stillHere := cleanCurr[oldKey]; !stillHere {
			disappearedByClus[oldSt.FirstClus] = oldKey
		}
	}
	renamedOldKeys := make(map[string]bool)

	// 3. Commit new, renamed, or modified files atomically
	anyIncomplete := false
	for _, f := range files {
		if f.Incomplete {
			anyIncomplete = true
			continue
		}
		key := strings.ToLower(f.RelPath)
		hostPath, err := w.safeHostPath(f.RelPath)
		if err != nil {
			continue
		}
		prev, existed := w.synced[key]

		// Check zero-copy rename first!
		if !existed && f.FirstClus >= 2 && f.MaxWriteSeq == 0 {
			if oldKey, ok := disappearedByClus[f.FirstClus]; ok {
				oldSt := w.synced[oldKey]
				if oldSt != nil && oldSt.Size == f.Size {
					if oldPath, oerr := w.safeHostPath(oldSt.RelPath); oerr == nil {
						if err := os.MkdirAll(filepath.Dir(hostPath), 0775); err == nil {
							if err := os.Rename(oldPath, hostPath); err == nil {
								if w.hostPool != nil {
									w.hostPool.RenamePath(oldPath, hostPath)
								}
								w.overlay.RenameHostPath(oldPath, hostPath)
								delete(w.synced, oldKey)
								renamedOldKeys[oldKey] = true
								w.synced[key] = &syncedEntryState{
									RelPath:      f.RelPath,
									IsDir:        false,
									Size:         f.Size,
									FirstClus:    f.FirstClus,
									LastWriteSeq: f.MaxWriteSeq,
									InitialClus:  oldSt.InitialClus,
								}
								log.Printf("[rw-sync] renamed zero-copy %s -> %s", oldSt.RelPath, f.RelPath)
								continue
							}
						}
					}
				}
			}
		}

		// Check case-only rename on existing unchanged file
		if existed && !prev.IsDir && prev.RelPath != f.RelPath &&
			prev.Size == f.Size && prev.FirstClus == f.FirstClus && f.MaxWriteSeq <= prev.LastWriteSeq {
			if oldPath, oerr := w.safeHostPath(prev.RelPath); oerr == nil {
				if err := os.Rename(oldPath, hostPath); err == nil {
					if w.hostPool != nil {
						w.hostPool.RenamePath(oldPath, hostPath)
					}
					w.overlay.RenameHostPath(oldPath, hostPath)
				}
			}
			prev.RelPath = f.RelPath
			continue
		}

		needsWrite := !existed || prev.IsDir || prev.Size != f.Size ||
			prev.FirstClus != f.FirstClus || f.MaxWriteSeq > prev.LastWriteSeq
		if !needsWrite {
			continue
		}

		if err := w.writeFileAtomically(f, hostPath, seqBefore); err != nil {
			log.Printf("[rw-sync] write %s failed: %v", f.RelPath, err)
			continue
		}
		if w.hostPool != nil {
			w.hostPool.InvalidatePath(hostPath)
		}
		w.overlay.InvalidateHostPath(hostPath)

		// Rebind full 4 KiB-aligned cluster pages back to the committed host file so CoW temp slots are freed!
		w.rebindCommittedFile(f, hostPath, seqBefore)

		w.synced[key] = &syncedEntryState{
			RelPath:      f.RelPath,
			IsDir:        false,
			Size:         f.Size,
			FirstClus:    f.FirstClus,
			LastWriteSeq: seqBefore,
		}
		log.Printf("[rw-sync] committed %s (%d bytes)", f.RelPath, f.Size)
	}

	// 4. Delete files & directories removed from virtual filesystem (deepest paths first!)
	type delItem struct {
		key   string
		state *syncedEntryState
	}
	var toDelete []delItem
	for k, st := range w.synced {
		if renamedOldKeys[k] {
			continue
		}
		if _, exists := cleanCurr[k]; !exists {
			toDelete = append(toDelete, delItem{key: k, state: st})
		}
	}
	sort.Slice(toDelete, func(i, j int) bool {
		di := strings.Count(toDelete[i].state.RelPath, "/")
		dj := strings.Count(toDelete[j].state.RelPath, "/")
		if di != dj {
			return di > dj // deepest first
		}
		// files before directories at same depth
		if toDelete[i].state.IsDir != toDelete[j].state.IsDir {
			return !toDelete[i].state.IsDir
		}
		return toDelete[i].state.RelPath > toDelete[j].state.RelPath
	})
	for _, item := range toDelete {
		hostPath, err := w.safeHostPath(item.state.RelPath)
		if err != nil {
			delete(w.synced, item.key)
			continue
		}
		if w.hostPool != nil {
			w.hostPool.InvalidatePath(hostPath)
		}
		w.overlay.DropRebindsForPath(hostPath)
		var rerr error
		if item.state.IsDir {
			rerr = os.Remove(hostPath)
			if rerr != nil && !os.IsNotExist(rerr) {
				// Directory may contain ignored OS junk or nested leftovers; remove cleanly if truly vanished
				rerr = os.RemoveAll(hostPath)
			}
		} else {
			rerr = os.Remove(hostPath)
		}
		if rerr != nil && !os.IsNotExist(rerr) {
			log.Printf("[rw-sync] delete %s warning: %v", item.state.RelPath, rerr)
		} else {
			log.Printf("[rw-sync] deleted %s", item.state.RelPath)
		}
		delete(w.synced, item.key)
	}

	if !anyIncomplete && w.overlay.DirtySeq() == seqBefore {
		w.lastSeq = seqBefore
	}
	return nil
}

func (w *WritableVirtualBackend) writeFileAtomically(f *virtFsEntry, hostPath string, expectedSeq uint64) error {
	parent := filepath.Dir(hostPath)
	if err := os.MkdirAll(parent, 0775); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(parent, ".gp_sync.*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = os.Remove(tmpPath)
		}
	}()

	buf := make([]byte, w.clusterBytes)
	var written uint64
	for _, clus := range f.Clusters {
		if written >= f.Size {
			break
		}
		want := w.clusterBytes
		if rem := f.Size - written; uint64(want) > rem {
			want = int64(rem)
		}
		virtOff := w.clusToByte(clus)
		if _, err := w.overlay.ReadAt(buf[:want], virtOff); err != nil {
			return err
		}
		if _, err := tmp.Write(buf[:want]); err != nil {
			return err
		}
		written += uint64(want)
	}
	if written < f.Size {
		return errors.New("cluster chain shorter than file size")
	}
	if err := tmp.Sync(); err != nil {
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if !f.ModTime.IsZero() {
		_ = os.Chtimes(tmpPath, f.ModTime, f.ModTime)
	}
	w.owner.apply(tmpPath, false)
	if err := os.Rename(tmpPath, hostPath); err != nil {
		return err
	}
	success = true
	return nil
}

func (w *WritableVirtualBackend) rebindCommittedFile(f *virtFsEntry, hostPath string, expectedSeq uint64) {
	if w.clusterBytes < cowPageSize || w.clusterBytes%cowPageSize != 0 || f.Size < cowPageSize {
		return
	}
	// Only rebind full 4 KiB pages strictly inside f.Size (preserving any partial final-page slack in CoW)
	fullBytes := int64(f.Size) &^ (cowPageSize - 1)
	if fullBytes <= 0 {
		return
	}
	// Coalesce contiguous cluster runs for compact rebind extents!
	var fileOff int64
	i := 0
	for i < len(f.Clusters) && fileOff < fullBytes {
		runStartClus := f.Clusters[i]
		runLenClus := int64(1)
		for i+int(runLenClus) < len(f.Clusters) &&
			f.Clusters[i+int(runLenClus)] == runStartClus+uint32(runLenClus) {
			runLenClus++
		}
		runBytes := runLenClus * w.clusterBytes
		if fileOff+runBytes > fullBytes {
			runBytes = fullBytes - fileOff
		}
		if runBytes >= cowPageSize {
			virtStart := w.clusToByte(runStartClus)
			if virtStart%cowPageSize == 0 {
				w.overlay.RebindFullPages(virtStart, virtStart+runBytes, hostPath, fileOff, expectedSeq)
			}
		}
		fileOff += runLenClus * w.clusterBytes
		i += int(runLenClus)
	}
}
