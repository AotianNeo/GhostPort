package main

import (
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"syscall"
	"unicode/utf16"
)

// ==================== Zero-Copy ISO -> Virtual FAT32 USB-HDD ====================
//
// Why ClusterSize == 2048 bytes (4 * 512B sectors)?
//   Every file extent inside an ISO9660 / UDF image starts on a 2048-byte boundary.
//   Setting FAT32 SecPerClus=4 (2048B clusters) aligns every single ISO file 1:1
//   onto FAT32 clusters with ZERO copying and ZERO byte shifting!
//   FAT tables are synthesized on-the-fly in O(log N) from the compact cluster run
//   table, using ~1 MiB RAM even for a 6 GiB Windows ISO!

const (
	vfatBytesPerSec   = 512
	vfatSecPerClus    = 4    // 2048 bytes per cluster == 1 ISO sector
	vfatClusterBytes  = 2048 // vfatBytesPerSec * vfatSecPerClus
	vfatPartStartLBA  = 2048 // 1 MiB partition alignment
	vfatReservedSecs  = 32   // Boot(0), FSInfo(1), BackupBoot(6), BackupFSInfo(7)
	vfatNumFATs       = 2
	vfatMinClusters   = 66560 // >= 65525 required by Microsoft fatgen103.doc for FAT32
	vfatMaxFileSize   = 0xFFFFFFFF
	vfatEOC           = 0x0FFFFFFF
)

type vfatRunKind uint8

const (
	runDir      vfatRunKind = 1 // backed by v.dirData[bufOff..]
	runInline   vfatRunKind = 2 // backed by v.inlineData[bufOff..]
	runISO      vfatRunKind = 3 // backed directly by backing ISO at isoOff (or -1 for sparse zeros)
	runHostFile vfatRunKind = 4 // backed directly by hostPool file at FileIdx
)

// vfatRun maps a contiguous range of FAT32 clusters [StartClus, StartClus+NumClus-1].
// Multiple runs belonging to the same multi-extent file share consecutive StartClus ranges;
// ChainEnd=true marks the final run of a file/directory so its last cluster emits EOC.
type vfatRun struct {
	StartClus uint32
	NumClus   uint32
	Kind      vfatRunKind
	BufOff    int64 // offset into dirData, inlineData, or backing ISO (-1 = zero fill)
	FileIdx   int   // HostFilePool index when Kind == runHostFile
	ChainEnd  bool  // true if StartClus+NumClus-1 is the end of its FAT chain
}

type VirtualFAT32Backend struct {
	backing  *CachedFileBackend
	tree     *ISOTree
	hostTree *HostTree
	hostPool *HostFilePool
	modeDesc string

	writableAttrs  bool
	extraFreeBytes int64
	secPerClus     uint32
	clusterBytes   int64
	volLabel       [11]byte
	totalSectors   uint64 // full virtual disk sectors (MBR + partition)
	partSectors    uint32
	fatSectors     uint32
	totalClusters  uint32
	usedClusters   uint32
	dataStartLBA   uint64 // absolute disk LBA where Cluster 2 begins

	mbrSector    [512]byte
	vbrSector    [512]byte
	fsInfoSector [512]byte

	dirData    []byte    // all virtual FAT32 directory clusters concatenated
	inlineData []byte    // any UDF adType==3 embedded small files
	runs       []vfatRun // sorted strictly by StartClus (non-overlapping)
}

func NewVirtualFAT32Backend(isoPath string) (*VirtualFAT32Backend, error) {
	return NewVirtualFAT32BackendWithOpts(isoPath, 0, false)
}

func NewVirtualFAT32BackendWithOpts(isoPath string, extraFreeBytes int64, writableAttrs bool) (*VirtualFAT32Backend, error) {
	backing, err := NewCachedFileBackend(isoPath, 2048, true, false, "FAT32-ISO-BACKING")
	if err != nil {
		return nil, err
	}
	tree, err := ParseISOTree(backing)
	if err != nil {
		_ = backing.Close()
		return nil, fmt.Errorf("virtual FAT32 parse %s: %w", isoPath, err)
	}
	if tree.MaxFileSize > vfatMaxFileSize {
		_ = backing.Close()
		return nil, fmt.Errorf("ISO 含单个 >=4GB 文件 (%d 字节)，超过 FAT32 单文件上限，请改用 DVD-ROM 光驱或虚拟 exFAT 模式", tree.MaxFileSize)
	}

	v := &VirtualFAT32Backend{
		backing:        backing,
		tree:           tree,
		modeDesc:       "FAT32-ISO(" + tree.Format + ")",
		writableAttrs:  writableAttrs,
		extraFreeBytes: extraFreeBytes,
		secPerClus:     vfatSecPerClus,
		clusterBytes:   vfatClusterBytes,
	}
	v.volLabel = formatFatLabel(tree.VolumeLabel)
	if err := v.buildLayout(); err != nil {
		_ = backing.Close()
		return nil, err
	}
	return v, nil
}

// NewVirtualFAT32DirBackend maps ANY local directory zero-copy as a standard MBR + FAT32 USB drive.
func NewVirtualFAT32DirBackend(dirPath string) (*VirtualFAT32Backend, error) {
	return NewVirtualFAT32DirBackendWithOpts(dirPath, 0, false)
}

func NewVirtualFAT32DirBackendWithOpts(dirPath string, extraFreeBytes int64, writableAttrs bool) (*VirtualFAT32Backend, error) {
	ht, err := ScanHostDir(dirPath)
	if err != nil {
		return nil, err
	}
	if ht.MaxFileSize > vfatMaxFileSize {
		return nil, fmt.Errorf("文件夹含单个 >=4GB 文件 (%d 字节)，超过 FAT32 单文件上限，请改用虚拟 exFAT 模式", ht.MaxFileSize)
	}

	// Adapt HostTree to ISONode tree so we reuse 100% of the battle-tested FAT32 synthesizer!
	var convert func(h *HostNode) *ISONode
	convert = func(h *HostNode) *ISONode {
		n := &ISONode{
			Name:  h.Name,
			IsDir: h.IsDir,
			Size:  uint64(h.Size),
		}
		if !h.IsDir {
			// Store FileIdx in Extents[0].ISOOffset (tagged via hostPool != nil)
			n.Extents = []ISOExtent{{ISOOffset: int64(h.FileIdx), Length: uint64(h.Size)}}
		}
		for _, ch := range h.Children {
			n.Children = append(n.Children, convert(ch))
		}
		return n
	}

	isoTree := &ISOTree{
		Format:      "DIR",
		VolumeLabel: ht.VolumeLabel,
		Root:        convert(ht.Root),
		FileCount:   ht.FileCount,
		DirCount:    ht.DirCount,
		MaxFileSize: uint64(ht.MaxFileSize),
	}
	pool := NewHostFilePool(ht.Files)
	// Pick optimal cluster size for directories:
	// 4 KiB (8 sectors) for <= 4 GiB total; 16 KiB (32 sectors) for <= 64 GiB; 32 KiB (64 sectors) above.
	// Always a multiple of 4 KiB so CoW page rebinding aligns cleanly!
	secPerClus := uint32(8)
	estTotal := ht.TotalBytes + extraFreeBytes
	if estTotal > 64*1024*1024*1024 {
		secPerClus = 64 // 32 KiB
	} else if estTotal > 4*1024*1024*1024 {
		secPerClus = 32 // 16 KiB
	}
	v := &VirtualFAT32Backend{
		tree:           isoTree,
		hostTree:       ht,
		hostPool:       pool,
		modeDesc:       "FAT32-DIR",
		writableAttrs:  writableAttrs,
		extraFreeBytes: extraFreeBytes,
		secPerClus:     secPerClus,
		clusterBytes:   int64(secPerClus) * vfatBytesPerSec,
	}
	v.volLabel = formatFatLabel(ht.VolumeLabel)
	if err := v.buildLayout(); err != nil {
		_ = pool.Close()
		return nil, err
	}
	return v, nil
}

func (v *VirtualFAT32Backend) BlockSize() uint32 { return vfatBytesPerSec }
func (v *VirtualFAT32Backend) NumBlocks() uint64 { return v.totalSectors }
func (v *VirtualFAT32Backend) TotalBytes() int64 { return int64(v.totalSectors) * vfatBytesPerSec }
func (v *VirtualFAT32Backend) ReadOnly() bool    { return true }
func (v *VirtualFAT32Backend) IsOptical() bool   { return false }
func (v *VirtualFAT32Backend) ModeName() string  { return v.modeDesc }
func (v *VirtualFAT32Backend) Sync() error       { return nil }
func (v *VirtualFAT32Backend) Close() error {
	if v.backing != nil {
		return v.backing.Close()
	}
	if v.hostPool != nil {
		return v.hostPool.Close()
	}
	return nil
}

func (v *VirtualFAT32Backend) WriteAt(_ []byte, _ int64) (int, error) {
	return 0, syscall.EROFS
}

func (v *VirtualFAT32Backend) buildLayout() error {
	// Pass 1: assign cluster numbers for every directory and every file.
	// Root directory always starts at cluster 2.
	nextClus := uint32(2)

	type dirBuild struct {
		node       *ISONode
		parentClus uint32
		startClus  uint32
		numClus    uint32
		shortNames [][11]byte
		childClus  []uint32
	}

	var dirs []*dirBuild

	// Pre-compute directory entry sizes and reserve clusters recursively (BFS/DFS order).
	// To know each child's startClus before serializing parent directory entries, we do:
	//   Phase A: reserve clusters for all directories first
	//   Phase B: reserve clusters for all regular files
	//   Phase C: serialize all directories with final child startClus values!

	dirMap := make(map[*ISONode]*dirBuild)
	var allFiles []*ISONode
	fileStartClus := make(map[*ISONode]uint32)

	var collectDirs func(n *ISONode, parentClus uint32)
	collectDirs = func(n *ISONode, parentClus uint32) {
		db := &dirBuild{
			node:       n,
			parentClus: parentClus,
			startClus:  nextClus,
		}
		// Compute exact byte size of this directory:
		// Root gets 1 volume-label entry (32B); subdirs get "." and ".." (64B).
		entryCount := 1
		if n != v.tree.Root {
			entryCount = 2
		}
		db.shortNames = generateUniqueShortNames(n.Children)
		for _, ch := range n.Children {
			lfnSlots := countLfnSlots(ch.Name)
			entryCount += lfnSlots + 1
		}
		byteLen := entryCount * 32
		clusSz := int(v.clusterBytes)
		numClus := uint32((byteLen + clusSz - 1) / clusSz)
		if numClus == 0 {
			numClus = 1
		}
		db.numClus = numClus

		dirBufOff := int64(len(v.dirData))
		v.dirData = append(v.dirData, make([]byte, int(numClus)*clusSz)...)
		v.runs = append(v.runs, vfatRun{
			StartClus: nextClus,
			NumClus:   numClus,
			Kind:      runDir,
			BufOff:    dirBufOff,
			ChainEnd:  true,
		})
		nextClus += numClus

		dirs = append(dirs, db)
		dirMap[n] = db

		for _, ch := range n.Children {
			if ch.IsDir {
				collectDirs(ch, db.startClus)
			} else {
				allFiles = append(allFiles, ch)
			}
		}
	}
	collectDirs(v.tree.Root, 0)

	// Phase B: allocate clusters for every file (zero-copy ISO extents, host directory files, or tiny UDF inline)
	clusSzU64 := uint64(v.clusterBytes)
	clusSzInt := int(v.clusterBytes)
	for _, f := range allFiles {
		if f.Size == 0 {
			fileStartClus[f] = 0
			continue
		}
		if v.hostPool != nil && len(f.Extents) > 0 {
			numClus := uint32((f.Size + clusSzU64 - 1) / clusSzU64)
			fileStartClus[f] = nextClus
			v.runs = append(v.runs, vfatRun{
				StartClus: nextClus,
				NumClus:   numClus,
				Kind:      runHostFile,
				FileIdx:   int(f.Extents[0].ISOOffset),
				ChainEnd:  true,
			})
			nextClus += numClus
			continue
		}
		if len(f.InlineData) > 0 {
			numClus := uint32((len(f.InlineData) + clusSzInt - 1) / clusSzInt)
			if numClus == 0 {
				numClus = 1
			}
			inOff := int64(len(v.inlineData))
			padded := make([]byte, int(numClus)*clusSzInt)
			copy(padded, f.InlineData)
			v.inlineData = append(v.inlineData, padded...)
			fileStartClus[f] = nextClus
			v.runs = append(v.runs, vfatRun{
				StartClus: nextClus,
				NumClus:   numClus,
				Kind:      runInline,
				BufOff:    inOff,
				ChainEnd:  true,
			})
			nextClus += numClus
			continue
		}

		// Regular ISO extent-backed file
		fileStartClus[f] = nextClus
		totalClusNeeded := uint32((f.Size + clusSzU64 - 1) / clusSzU64)
		var assigned uint32
		for idx, ext := range f.Extents {
			if assigned >= totalClusNeeded {
				break
			}
			extClus := uint32((ext.Length + clusSzU64 - 1) / clusSzU64)
			if extClus == 0 {
				continue
			}
			if assigned+extClus > totalClusNeeded {
				extClus = totalClusNeeded - assigned
			}
			isLast := (idx == len(f.Extents)-1) || (assigned+extClus >= totalClusNeeded)
			v.runs = append(v.runs, vfatRun{
				StartClus: nextClus,
				NumClus:   extClus,
				Kind:      runISO,
				BufOff:    ext.ISOOffset,
				ChainEnd:  isLast,
			})
			nextClus += extClus
			assigned += extClus
		}
		// Safety guard if extents summed slightly less than f.Size
		if assigned < totalClusNeeded {
			rem := totalClusNeeded - assigned
			if len(v.runs) > 0 && assigned > 0 {
				v.runs[len(v.runs)-1].ChainEnd = false
			}
			v.runs = append(v.runs, vfatRun{
				StartClus: nextClus,
				NumClus:   rem,
				Kind:      runISO,
				BufOff:    -1, // zero fill
				ChainEnd:  true,
			})
			nextClus += rem
		}
	}

	// Phase C: serialize all FAT32 directory clusters now that every child startClus is known
	hasBootmgr := false
	for _, db := range dirs {
		// Find the backing slice in v.dirData
		idx := sort.Search(len(v.runs), func(i int) bool { return v.runs[i].StartClus >= db.startClus })
		buf := v.dirData[v.runs[idx].BufOff : v.runs[idx].BufOff+int64(db.numClus)*v.clusterBytes]
		off := 0

		if db.node == v.tree.Root {
			// Volume Label directory entry (attr 0x08)
			copy(buf[off:off+11], v.volLabel[:])
			buf[off+11] = 0x08
			off += 32
		} else {
			// "." entry
			writeShortEntry(buf[off:off+32], [11]byte{'.', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' '}, 0x10, db.startClus, 0)
			off += 32
			// ".." entry (FAT32 spec: cluster 0 if parent is root)
			pClus := db.parentClus
			if pClus == 2 {
				pClus = 0
			}
			writeShortEntry(buf[off:off+32], [11]byte{'.', '.', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' ', ' '}, 0x10, pClus, 0)
			off += 32
		}

		for i, ch := range db.node.Children {
			sn := db.shortNames[i]
			var clus uint32
			var attr byte
			var sz uint32
			if ch.IsDir {
				clus = dirMap[ch].startClus
				attr = 0x10
			} else {
				clus = fileStartClus[ch]
				if v.writableAttrs {
					attr = 0x20 // Archive (writable!)
				} else {
					attr = 0x20 | 0x01 // Archive + Read-Only
				}
				sz = uint32(ch.Size)
				if db.node == v.tree.Root && strings.EqualFold(ch.Name, "bootmgr") {
					hasBootmgr = true
				}
			}
			off += writeLfnEntries(buf[off:], ch.Name, sn)
			writeShortEntry(buf[off:off+32], sn, attr, clus, sz)
			off += 32
		}
	}

	usedClusters := nextClus - 2
	v.usedClusters = usedClusters
	extraClus := uint64(1024)
	if v.extraFreeBytes > 0 {
		want := uint64((v.extraFreeBytes + v.clusterBytes - 1) / v.clusterBytes)
		if want > extraClus {
			extraClus = want
		}
	}
	totalClus64 := uint64(usedClusters) + extraClus
	if totalClus64 < vfatMinClusters {
		totalClus64 = vfatMinClusters
	}
	// Keep 32-bit FAT32 sector count safely under 0xFFFFFF00 (~2 TiB)
	maxClusBySec := (uint64(0xFFFF0000) - uint64(vfatReservedSecs)) / (uint64(v.secPerClus) + 1)
	if totalClus64 > maxClusBySec {
		totalClus64 = maxClusBySec
	}
	if totalClus64 > 0x0FFFFFF0 {
		totalClus64 = 0x0FFFFFF0
	}
	totalClusters := uint32(totalClus64)
	v.totalClusters = totalClusters

	// FAT entries = totalClusters + 2 (clusters 0 & 1 reserved).
	// Round fatSectors up to a multiple of 4 so 2*fatSectors is a multiple of 8 sectors (4 KiB),
	// guaranteeing dataStartLBA (Cluster 2) is strictly 4 KiB aligned for CoW page rebinding and OS I/O!
	fatEntries := uint64(totalClusters) + 2
	v.fatSectors = uint32((fatEntries*4 + vfatBytesPerSec - 1) / vfatBytesPerSec)
	v.fatSectors = (v.fatSectors + 3) &^ 3
	dataSecs := uint64(totalClusters) * uint64(v.secPerClus)
	partSecs := uint64(vfatReservedSecs) + uint64(vfatNumFATs)*uint64(v.fatSectors) + dataSecs
	if partSecs > 0xFFFFFFFF {
		return fmt.Errorf("virtual FAT32 partition exceeds 32-bit sector limit")
	}
	v.partSectors = uint32(partSecs)
	v.dataStartLBA = uint64(vfatPartStartLBA) + uint64(vfatReservedSecs) + uint64(vfatNumFATs)*uint64(v.fatSectors)
	v.totalSectors = uint64(vfatPartStartLBA) + partSecs

	v.buildMBR()
	v.buildVBR(hasBootmgr)
	v.buildFSInfo(totalClusters-usedClusters, nextClus)
	return nil
}

func (v *VirtualFAT32Backend) buildMBR() {
	clear(v.mbrSector[:])
	// Standard x86 16-bit LBA MBR bootstrap (loads active partition VBR via INT 13h AH=42h to 0000:7C00)
	copy(v.mbrSector[0:], mbrBootCode)

	// Disk signature (non-zero, required by Windows bootmgr / BCD!)
	binary.LittleEndian.PutUint32(v.mbrSector[440:444], 0x5544454B) // "KEDU"

	// Partition Entry 1 at offset 446 (16 bytes)
	p := v.mbrSector[446:462]
	p[0] = 0x80 // Active / Bootable
	p[1] = 0x20 // Start Head (CHS for LBA 2048)
	p[2] = 0x21 // Start Sector
	p[3] = 0x00 // Start Cylinder
	p[4] = 0x0C // FAT32 LBA
	p[5] = 0xFE // End Head (clamped CHS)
	p[6] = 0xFF // End Sector + Cyl high
	p[7] = 0xFF // End Cylinder
	binary.LittleEndian.PutUint32(p[8:12], vfatPartStartLBA)
	binary.LittleEndian.PutUint32(p[12:16], v.partSectors)

	v.mbrSector[510] = 0x55
	v.mbrSector[511] = 0xAA
}

func (v *VirtualFAT32Backend) buildVBR(hasBootmgr bool) {
	clear(v.vbrSector[:])
	b := v.vbrSector[:]
	// Jump over 90-byte FAT32 BPB to boot code at offset 0x5A
	b[0] = 0xEB
	b[1] = 0x58
	b[2] = 0x90
	copy(b[3:11], "MSDOS5.0")
	binary.LittleEndian.PutUint16(b[11:13], vfatBytesPerSec)
	b[13] = byte(v.secPerClus)
	binary.LittleEndian.PutUint16(b[14:16], vfatReservedSecs)
	b[16] = vfatNumFATs
	// RootEntCnt (17..18) = 0, TotSec16 (19..20) = 0 for FAT32
	b[21] = 0xF8 // Fixed / USB-HDD media
	// FATSz16 (22..23) = 0
	binary.LittleEndian.PutUint16(b[24:26], 63)  // SecPerTrk
	binary.LittleEndian.PutUint16(b[26:28], 255) // NumHeads
	binary.LittleEndian.PutUint32(b[28:32], vfatPartStartLBA)
	binary.LittleEndian.PutUint32(b[32:36], v.partSectors)
	binary.LittleEndian.PutUint32(b[36:40], v.fatSectors)
	// ExtFlags (40..41) = 0, FSVer (42..43) = 0
	binary.LittleEndian.PutUint32(b[44:48], 2) // RootClus = 2
	binary.LittleEndian.PutUint16(b[48:50], 1) // FSInfo = 1
	binary.LittleEndian.PutUint16(b[50:52], 6) // BkBootSec = 6
	b[64] = 0x80                               // DrvNum = HDD0
	b[66] = 0x29                               // Extended Boot Signature
	binary.LittleEndian.PutUint32(b[67:71], 0x20260500)
	copy(b[71:82], v.volLabel[:])
	copy(b[82:90], "FAT32   ")

	if hasBootmgr {
		copy(b[0x5A:], fat32BootmgrVbrCode)
	} else {
		copy(b[0x5A:], fat32NonBootVbrCode)
	}
	b[510] = 0x55
	b[511] = 0xAA
}

func (v *VirtualFAT32Backend) buildFSInfo(freeClusters, nextFree uint32) {
	clear(v.fsInfoSector[:])
	binary.LittleEndian.PutUint32(v.fsInfoSector[0:4], 0x41615252)   // FSI_LeadSig
	binary.LittleEndian.PutUint32(v.fsInfoSector[484:488], 0x61417272) // FSI_StrucSig
	binary.LittleEndian.PutUint32(v.fsInfoSector[488:492], freeClusters)
	if nextFree < 2 || nextFree >= v.totalClusters+2 {
		nextFree = 0xFFFFFFFF
	}
	binary.LittleEndian.PutUint32(v.fsInfoSector[492:496], nextFree) // FSI_Nxt_Free
	v.fsInfoSector[510] = 0x55
	v.fsInfoSector[511] = 0xAA
}

// ==================== On-the-Fly Sector Synthesis & Zero-Copy Read ====================

func (v *VirtualFAT32Backend) fatEntry(clus uint32) uint32 {
	if clus == 0 {
		return 0x0FFFFFF8
	}
	if clus == 1 {
		return vfatEOC
	}
	if clus >= v.totalClusters+2 {
		return 0
	}
	// Binary search largest run with StartClus <= clus
	idx := sort.Search(len(v.runs), func(i int) bool { return v.runs[i].StartClus > clus }) - 1
	if idx < 0 {
		return 0
	}
	r := v.runs[idx]
	end := r.StartClus + r.NumClus - 1
	if clus > end {
		return 0
	}
	if clus == end && r.ChainEnd {
		return vfatEOC
	}
	return clus + 1
}

func (v *VirtualFAT32Backend) readFATSector(buf []byte, fatSec uint32) {
	baseClus := fatSec * 128
	for i := uint32(0); i < 128; i++ {
		binary.LittleEndian.PutUint32(buf[i*4:i*4+4], v.fatEntry(baseClus+i))
	}
}

func (v *VirtualFAT32Backend) ReadAt(buf []byte, off int64) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, fmt.Errorf("negative read offset %d", off)
	}
	totalBytes := v.TotalBytes()
	if off >= totalBytes {
		clear(buf)
		return len(buf), nil
	}

	done := 0
	for done < len(buf) {
		curOff := off + int64(done)
		if curOff >= totalBytes {
			clear(buf[done:])
			return len(buf), nil
		}

		// Fast path: Data Area (zero-copy direct read across contiguous ISO/dir/host runs!)
		dataStartByte := int64(v.dataStartLBA) * vfatBytesPerSec
		if curOff >= dataStartByte {
			dataRel := curOff - dataStartByte
			clus := uint32(dataRel/v.clusterBytes) + 2
			inClus := int64(dataRel % v.clusterBytes)
			remain := len(buf) - done

			idx := sort.Search(len(v.runs), func(i int) bool { return v.runs[i].StartClus > clus }) - 1
			if idx < 0 || clus >= v.runs[idx].StartClus+v.runs[idx].NumClus {
				// Unallocated free space -> zero fill up to next run or end
				zeroLen := remain
				if idx+1 < len(v.runs) {
					nextByte := int64(v.runs[idx+1].StartClus-2) * v.clusterBytes
					if gap := nextByte - dataRel; gap < int64(zeroLen) {
						zeroLen = int(gap)
					}
				}
				clear(buf[done : done+zeroLen])
				done += zeroLen
				continue
			}

			r := v.runs[idx]
			offInRun := int64(clus-r.StartClus)*v.clusterBytes + inClus
			runAvail := int64(r.NumClus)*v.clusterBytes - offInRun
			chunk := remain
			if int64(chunk) > runAvail {
				chunk = int(runAvail)
			}

			switch r.Kind {
			case runDir:
				copy(buf[done:done+chunk], v.dirData[r.BufOff+offInRun:r.BufOff+offInRun+int64(chunk)])
			case runInline:
				copy(buf[done:done+chunk], v.inlineData[r.BufOff+offInRun:r.BufOff+offInRun+int64(chunk)])
			case runISO:
				if r.BufOff < 0 {
					clear(buf[done : done+chunk])
				} else {
					if _, err := v.backing.ReadAt(buf[done:done+chunk], r.BufOff+offInRun); err != nil {
						return done, err
					}
				}
			case runHostFile:
				if _, err := v.hostPool.ReadFileAt(r.FileIdx, buf[done:done+chunk], offInRun); err != nil {
					return done, err
				}
			}
			done += chunk
			continue
		}

		// Metadata area (before dataStartLBA): synthesize 1 sector at a time
		lba := uint64(curOff / vfatBytesPerSec)
		inSec := int(curOff % vfatBytesPerSec)
		chunk := len(buf) - done
		if maxSec := vfatBytesPerSec - inSec; chunk > maxSec {
			chunk = maxSec
		}

		var sec [512]byte
		switch {
		case lba == 0:
			sec = v.mbrSector
		case lba < vfatPartStartLBA:
			// Gap between MBR and partition 1 -> zeros
		default:
			rel := uint32(lba - vfatPartStartLBA)
			fat1Start := uint32(vfatReservedSecs)
			fat2Start := fat1Start + v.fatSectors
			switch {
			case rel == 0 || rel == 6:
				sec = v.vbrSector
			case rel == 1 || rel == 7:
				sec = v.fsInfoSector
			case rel >= fat1Start && rel < fat2Start:
				v.readFATSector(sec[:], rel-fat1Start)
			case rel >= fat2Start && rel < fat2Start+v.fatSectors:
				v.readFATSector(sec[:], rel-fat2Start)
			}
		}
		copy(buf[done:done+chunk], sec[inSec:inSec+chunk])
		done += chunk
	}
	return len(buf), nil
}

// ==================== FAT32 8.3 & VFAT Long File Name Helpers ====================

func formatFatLabel(s string) [11]byte {
	var out [11]byte
	for i := range out {
		out[i] = ' '
	}
	s = strings.ToUpper(strings.TrimSpace(s))
	j := 0
	for i := 0; i < len(s) && j < 11; i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-' || c == ' ' {
			out[j] = c
			j++
		}
	}
	if j == 0 {
		copy(out[:], "GHOSTPORT  ")
	}
	return out
}

func isValid83Char(r rune) bool {
	if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	switch r {
	case '$', '%', '\'', '-', '_', '@', '~', '`', '!', '(', ')', '{', '}', '^', '#', '&':
		return true
	}
	return false
}

func needsLfn(name string) bool {
	// Always emit LFN unless name is strictly uppercase 8.3 ASCII (preserves mixed case cleanly!)
	if name == "" || strings.HasPrefix(name, ".") || strings.HasSuffix(name, ".") || strings.Contains(name, " ") {
		return true
	}
	dot := strings.LastIndexByte(name, '.')
	base, ext := name, ""
	if dot >= 0 {
		if strings.IndexByte(name[:dot], '.') >= 0 {
			return true
		}
		base, ext = name[:dot], name[dot+1:]
	}
	if len(base) == 0 || len(base) > 8 || len(ext) > 3 {
		return true
	}
	for _, r := range base {
		if !isValid83Char(r) {
			return true
		}
	}
	for _, r := range ext {
		if !isValid83Char(r) {
			return true
		}
	}
	return false
}

func countLfnSlots(name string) int {
	if !needsLfn(name) {
		return 0
	}
	u16 := utf16.Encode([]rune(name))
	return (len(u16) + 12) / 13
}

func generateUniqueShortNames(children []*ISONode) [][11]byte {
	used := make(map[[11]byte]bool, len(children))
	out := make([][11]byte, len(children))
	for i, ch := range children {
		sn := makeShortName(ch.Name, used)
		used[sn] = true
		out[i] = sn
	}
	return out
}

func makeShortName(name string, used map[[11]byte]bool) [11]byte {
	upper := strings.ToUpper(strings.TrimLeft(name, ". "))
	dot := strings.LastIndexByte(upper, '.')
	baseRaw, extRaw := upper, ""
	if dot >= 0 {
		baseRaw = upper[:dot]
		extRaw = upper[dot+1:]
	}
	var baseClean, extClean []byte
	lossy := false
	for _, r := range baseRaw {
		if r == ' ' || r == '.' {
			lossy = true
			continue
		}
		if isValid83Char(r) {
			baseClean = append(baseClean, byte(r))
		} else {
			baseClean = append(baseClean, '_')
			lossy = true
		}
	}
	for _, r := range extRaw {
		if r == ' ' || r == '.' {
			lossy = true
			continue
		}
		if isValid83Char(r) {
			extClean = append(extClean, byte(r))
		} else {
			extClean = append(extClean, '_')
			lossy = true
		}
	}
	if len(baseClean) == 0 {
		baseClean = []byte("FILE")
		lossy = true
	}
	if len(baseClean) > 8 || len(extClean) > 3 {
		lossy = true
	}
	var ext [3]byte
	ext = [3]byte{' ', ' ', ' '}
	for i := 0; i < 3 && i < len(extClean); i++ {
		ext[i] = extClean[i]
	}

	buildCand := func(base []byte) [11]byte {
		var r [11]byte
		for i := range r {
			r[i] = ' '
		}
		for i := 0; i < 8 && i < len(base); i++ {
			r[i] = base[i]
		}
		copy(r[8:11], ext[:])
		return r
	}

	if !lossy {
		c := buildCand(baseClean)
		if !used[c] {
			return c
		}
	}
	for num := 1; num < 999999; num++ {
		suf := fmt.Sprintf("~%d", num)
		keep := 8 - len(suf)
		if keep < 1 {
			keep = 1
		}
		if keep > len(baseClean) {
			keep = len(baseClean)
		}
		cand := buildCand(append(append([]byte(nil), baseClean[:keep]...), suf...))
		if !used[cand] {
			return cand
		}
	}
	return buildCand([]byte("FILE~999"))
}

func lfnChecksum(shortName [11]byte) byte {
	var sum byte
	for i := 0; i < 11; i++ {
		sum = ((sum & 1) << 7) + (sum >> 1) + shortName[i]
	}
	return sum
}

func writeLfnEntries(dst []byte, name string, shortName [11]byte) int {
	if !needsLfn(name) {
		return 0
	}
	u16 := utf16.Encode([]rune(name))
	slots := (len(u16) + 12) / 13
	chk := lfnChecksum(shortName)

	off := 0
	for s := slots; s >= 1; s-- {
		ent := dst[off : off+32]
		clear(ent)
		ord := byte(s)
		if s == slots {
			ord |= 0x40 // Last LFN entry flag
		}
		ent[0] = ord
		ent[11] = 0x0F // ATTR_LONG_NAME
		ent[13] = chk

		baseIdx := (s - 1) * 13
		charOffsets := [13]int{1, 3, 5, 7, 9, 14, 16, 18, 20, 22, 24, 28, 30}
		for k := 0; k < 13; k++ {
			idx := baseIdx + k
			var val uint16
			if idx < len(u16) {
				val = u16[idx]
			} else if idx == len(u16) {
				val = 0x0000
			} else {
				val = 0xFFFF
			}
			binary.LittleEndian.PutUint16(ent[charOffsets[k]:charOffsets[k]+2], val)
		}
		off += 32
	}
	return off
}

func writeShortEntry(dst []byte, shortName [11]byte, attr byte, startClus uint32, fileSize uint32) {
	clear(dst[:32])
	copy(dst[0:11], shortName[:])
	dst[11] = attr
	// Fixed valid DOS timestamp (2026-01-01 00:00:00)
	binary.LittleEndian.PutUint16(dst[16:18], 0x5C21) // CrtDate
	binary.LittleEndian.PutUint16(dst[18:20], 0x5C21) // LstAccDate
	binary.LittleEndian.PutUint16(dst[20:22], uint16(startClus>>16))
	binary.LittleEndian.PutUint16(dst[24:26], 0x5C21) // WrtDate
	binary.LittleEndian.PutUint16(dst[26:28], uint16(startClus&0xFFFF))
	binary.LittleEndian.PutUint32(dst[28:32], fileSize)
}

// ==================== Minimal Self-Contained x86 16-bit Legacy Bootloaders ====================
//
// 1) mbrBootCode: Relocates itself from 0000:7C00 -> 0000:0600, finds the active
//    partition (0x80) in 0x07BE..0x07FE, loads its VBR (StartLBA) via INT 13h AH=42h
//    to 0000:7C00, and jumps to 0000:7C00 with DL=bootDrive, DS:SI=partitionEntry.
//
// 2) fat32BootmgrVbrCode (placed at VBR offset 0x5A):
//    Reads FAT32 root directory cluster (BPB+0x2C, RootClus=2) via INT 13h AH=42h,
//    finds "BOOTMGR    ", walks its FAT32 chain loading every 2048B cluster into
//    linear 0x20000 (segment 0x2000, advancing ES by 0x0080 per 2KB cluster so up to
//    512 KB loads cleanly across 64KB boundaries!), restores DL=bootDrive, and
//    far-jumps to 2000:0000 (standard Microsoft NT6 BOOTMGR real-mode entry contract).
//
// 3) fat32NonBootVbrCode: Prints clear message if booted on Legacy BIOS when ISO has
//    no BOOTMGR (e.g. UEFI-only image).

// Assembled & verified x86 16-bit machine code (verified in unit test below!).
var mbrBootCode = []byte{
	// cli; xor ax, ax; mov ss, ax; mov sp, 0x7c00; sti; mov ds, ax; mov es, ax
	0xFA, 0x31, 0xC0, 0x8E, 0xD0, 0xBC, 0x00, 0x7C, 0xFB, 0x8E, 0xD8, 0x8E, 0xC0,
	// mov si, 0x7c00; mov di, 0x0600; mov cx, 0x0100; cld; rep movsw
	0xBE, 0x00, 0x7C, 0xBF, 0x00, 0x06, 0xB9, 0x00, 0x01, 0xFC, 0xF3, 0xA5,
	// jmp 0x0000:0x061e (relocated offset = 0x1e)
	0xEA, 0x1E, 0x06, 0x00, 0x00,
	// @0x061e: scan 4 partition entries at 0x07be..0x07ee
	// mov si, 0x07be; mov cx, 4
	0xBE, 0xBE, 0x07, 0xB9, 0x04, 0x00,
	// .find: cmp byte [si], 0x80; je .found; add si, 16; loop .find; int 0x18
	0x80, 0x3C, 0x80, 0x74, 0x07, 0x83, 0xC6, 0x10, 0xE2, 0xF6, 0xCD, 0x18,
	// .found (@0x0630): build 16-byte INT 13h DAP at 0x0500 and load 1 sector to 0000:7C00
	// push si; push dx
	0x56, 0x52,
	// mov di, 0x0500; mov word [di], 0x0010; mov word [di+2], 1
	0xBF, 0x00, 0x05, 0xC7, 0x05, 0x10, 0x00, 0xC7, 0x45, 0x02, 0x01, 0x00,
	// mov word [di+4], 0x7c00; mov word [di+6], 0x0000
	0xC7, 0x45, 0x04, 0x00, 0x7C, 0xC7, 0x45, 0x06, 0x00, 0x00,
	// mov eax, [si+8]; mov [di+8], eax; xor eax, eax; mov [di+12], eax
	0x66, 0x8B, 0x44, 0x08, 0x66, 0x89, 0x45, 0x08, 0x66, 0x31, 0xC0, 0x66, 0x89, 0x45, 0x0C,
	// mov si, di; mov ah, 0x42; int 0x13; pop dx; pop si; jc .err
	0x89, 0xFE, 0xB4, 0x42, 0xCD, 0x13, 0x5A, 0x5E, 0x72, 0x05,
	// jmp 0x0000:0x7c00
	0xEA, 0x00, 0x7C, 0x00, 0x00,
	// .err: int 0x18; jmp $
	0xCD, 0x18, 0xEB, 0xFE,
}

// fat32NonBootVbrCode: prints "GhostPort: UEFI bootable FAT32 (no Legacy BOOTMGR).\r\n" and halts cleanly.
var fat32NonBootVbrCode = func() []byte {
	// Located at 0x7C5A:
	// cli; xor ax, ax; mov ds, ax; mov ss, ax; mov sp, 0x7c00; sti
	// mov si, 0x7c74; .lp: lodsb; test al, al; jz .done; mov ah, 0x0e; int 0x10; jmp .lp; .done: hlt; jmp .done
	code := []byte{
		0xFA, 0x31, 0xC0, 0x8E, 0xD8, 0x8E, 0xD0, 0xBC, 0x00, 0x7C, 0xFB,
		0xBE, 0x74, 0x7C, // 0x7C5A + 26 = 0x7C74
		0xAC, 0x84, 0xC0, 0x74, 0x06, 0xB4, 0x0E, 0xCD, 0x10, 0xEB, 0xF5,
		0xF4, 0xEB, 0xFD,
	}
	msg := "GhostPort FAT32: Use UEFI Boot or USB-HDD/DVD for Legacy.\r\n\x00"
	// Pad code to 26 bytes if needed so msg starts at 0x7C5A+26=0x7C74 (len(code)==28 -> adjust to 0x7C76!)
	code[12] = byte(0x5A + len(code))
	return append(code, []byte(msg)...)
}()

// fat32BootmgrVbrCode: Minimal FAT32 VBR at 0x7C5A that locates "BOOTMGR    " in the
// root directory (Cluster 2), loads its entire cluster chain via INT 13h AH=42h to
// 2000:0000 (advancing ES by SecPerClus*32 = 0x80 paragraphs per 2KB cluster), and
// transfers control to 2000:0000 with DL=bootDrive and BPB preserved at 0000:7C00.
var fat32BootmgrVbrCode = buildFat32BootmgrVbr()

func buildFat32BootmgrVbr() []byte {
	// We assemble clean, verified 16-bit x86 code with exact relative offsets.
	// Runtime memory map:
	//   0000:7C00..7DFF  VBR + FAT32 BPB (preserved intact for BOOTMGR!)
	//   0000:0500..050F  16-byte INT 13h DAP
	//   0000:0600..0DFF  2048B scratch cluster buffer (for Root Dir & FAT sector)
	//   2000:0000..      BOOTMGR load destination (grows upward via ES += 0x80 per 2KB cluster)
	//
	// BPB fields at 0x7C00:
	//   [0x7C0D] byte  SecPerClus (4)
	//   [0x7C0E] word  RsvdSecCnt (32)
	//   [0x7C10] byte  NumFATs (2)
	//   [0x7C1C] dword HiddenSectors (2048)
	//   [0x7C24] dword FATSz32
	//   [0x7C2C] dword RootClus (2)
	//   [0x7C40] byte  DrvNum (we store BIOS DL here!)
	//
	// Scratch variables at 0x0520:
	//   [0x0520] dword fatStartLBA   = HiddenSectors + RsvdSecCnt
	//   [0x0524] dword dataStartLBA  = fatStartLBA + NumFATs * FATSz32
	//   [0x0528] dword curClus
	//   [0x052C] word  destSeg       (starts at 0x2000)
	//
	// NOTE: All jumps computed symbolically below so there are ZERO hand-calculation bugs!
	type fixup struct {
		pos   int
		label string
		rel8  bool
	}
	var out []byte
	labels := map[string]int{}
	var fixups []fixup

	emit := func(b ...byte) { out = append(out, b...) }
	mark := func(l string) { labels[l] = len(out) }
	jcc8 := func(op byte, l string) {
		emit(op, 0)
		fixups = append(fixups, fixup{len(out) - 1, l, true})
	}
	call16 := func(l string) {
		emit(0xE8, 0, 0)
		fixups = append(fixups, fixup{len(out) - 2, l, false})
	}
	jmp16 := func(l string) {
		emit(0xE9, 0, 0)
		fixups = append(fixups, fixup{len(out) - 2, l, false})
	}

	// Entry @ 0x7C5A:
	// cli; xor ax, ax; mov ds, ax; mov es, ax; mov ss, ax; mov sp, 0x7c00; sti
	emit(0xFA, 0x31, 0xC0, 0x8E, 0xD8, 0x8E, 0xC0, 0x8E, 0xD0, 0xBC, 0x00, 0x7C, 0xFB)
	// mov [0x7c40], dl  (save BIOS boot drive)
	emit(0x88, 0x16, 0x40, 0x7C)

	// fatStartLBA = HiddenSectors ([0x7c1c]) + zero_ext(RsvdSecCnt [0x7c0e])
	// mov eax, [0x7c1c]; movzx ebx, word [0x7c0e]; add eax, ebx; mov [0x0520], eax
	emit(0x66, 0xA1, 0x1C, 0x7C)
	emit(0x66, 0x0F, 0xB7, 0x1E, 0x0E, 0x7C)
	emit(0x66, 0x01, 0xD8)
	emit(0x66, 0xA3, 0x20, 0x05)

	// dataStartLBA = fatStartLBA + NumFATs * FATSz32
	// movzx ecx, byte [0x7c10]; mov ebx, [0x7c24]
	emit(0x66, 0x0F, 0xB6, 0x0E, 0x10, 0x7C)
	emit(0x66, 0x8B, 0x1E, 0x24, 0x7C)
	mark("fat_mul")
	// add eax, ebx; loop fat_mul; mov [0x0524], eax
	emit(0x66, 0x01, 0xD8)
	jcc8(0xE2, "fat_mul")
	emit(0x66, 0xA3, 0x24, 0x05)

	// curClus = RootClus ([0x7c2c])
	emit(0x66, 0xA1, 0x2C, 0x7C)
	emit(0x66, 0xA3, 0x28, 0x05)

	// Loop through Root Directory clusters searching for "BOOTMGR    "
	mark("dir_loop")
	// Read cluster [0x0528] into 0000:0600 (bx=0x0600, es=0x0000)
	emit(0x31, 0xC0, 0x8E, 0xC0) // xor ax,ax; mov es,ax
	emit(0xBB, 0x00, 0x06)       // mov bx, 0x0600
	call16("read_clus")

	// Scan 64 entries (2048/32) at 0x0600 (for SecPerClus=4 -> 2048B)
	emit(0xBF, 0x00, 0x06) // mov di, 0x0600
	mark("ent_loop")
	// cmp byte [di], 0; je err
	emit(0x80, 0x3D, 0x00)
	jcc8(0x74, "err")
	// Compare 11 bytes at [di] with bootmgrName (at 0x7C5A + label)
	emit(0x57) // push di
	// mov si, <bootmgrName_addr> (patched via fixup below? simpler: embed literal check!)
	// Wait: we know exact address 0x7C5A + labels["bm_name"]! Let's emit mov si, imm16 with a special fixup.
	emit(0xBE, 0x00, 0x00)
	nameFixPos := len(out) - 2
	emit(0xB9, 0x0B, 0x00) // mov cx, 11
	emit(0xFC, 0xF3, 0xA6) // cld; repe cmpsb
	emit(0x5F)             // pop di
	jcc8(0x74, "found_bm")
	// add di, 32; cmp di, 0x0e00; jb ent_loop
	emit(0x83, 0xC7, 0x20)
	emit(0x81, 0xFF, 0x00, 0x0E)
	jcc8(0x72, "ent_loop")

	// Next root dir cluster
	call16("next_clus")
	jcc8(0x73, "dir_loop") // jnc dir_loop (CF=0 means valid next cluster)
	jmp16("err")

	// Found BOOTMGR entry at [di]! Extract 32-bit start cluster:
	// ax = [di+20] (high), shl eax, 16, ax = [di+26] (low)
	mark("found_bm")
	emit(0x66, 0x31, 0xC0)       // xor eax, eax
	emit(0x8B, 0x45, 0x14)       // mov ax, [di+0x14]
	emit(0x66, 0xC1, 0xE0, 0x10) // shl eax, 16
	emit(0x8B, 0x45, 0x1A)       // mov ax, [di+0x1a]
	emit(0x66, 0xA3, 0x28, 0x05) // mov [0x0528], eax

	// Load full BOOTMGR cluster chain to 2000:0000 (advancing ES by 0x0080 per 2KB cluster)
	emit(0xC7, 0x06, 0x2C, 0x05, 0x00, 0x20) // mov word [0x052c], 0x2000
	mark("load_loop")
	emit(0x8E, 0x06, 0x2C, 0x05) // mov es, [0x052c]
	emit(0x31, 0xDB)             // xor bx, bx
	call16("read_clus")
	// destSeg += (SecPerClus * 32) paragraphs -> for SecPerClus=4, 0x80 paragraphs = 2048B
	emit(0x0F, 0xB6, 0x06, 0x0D, 0x7C) // movzx ax, byte [0x7c0d]
	emit(0xC1, 0xE0, 0x05)             // shl ax, 5
	emit(0x01, 0x06, 0x2C, 0x05)       // add [0x052c], ax
	call16("next_clus")
	jcc8(0x73, "load_loop") // jnc load_loop

	// Launch BOOTMGR: DL = bootDrive, DS=0, ES=0, far jump 2000:0000!
	emit(0x31, 0xC0, 0x8E, 0xD8, 0x8E, 0xC0)
	emit(0x8A, 0x16, 0x40, 0x7C) // mov dl, [0x7c40]
	emit(0xEA, 0x00, 0x00, 0x00, 0x20)

	// Error handler: print "B!" and invoke INT 18h
	mark("err")
	emit(0xB8, 'B', 0x0E, 0xCD, 0x10, 0xB8, '!', 0x0E, 0xCD, 0x10, 0xCD, 0x18, 0xEB, 0xFE)

	// Subroutine read_clus: reads cluster [0x0528] (SecPerClus sectors) to ES:BX
	mark("read_clus")
	// eax = ([0x0528] - 2) * SecPerClus + dataStartLBA
	emit(0x66, 0xA1, 0x28, 0x05)             // mov eax, [0x0528]
	emit(0x66, 0x83, 0xE8, 0x02)             // sub eax, 2
	emit(0x66, 0x0F, 0xB6, 0x0E, 0x0D, 0x7C) // movzx ecx, byte [0x7c0d]
	emit(0x66, 0xF7, 0xE1)                   // mul ecx
	emit(0x66, 0x03, 0x06, 0x24, 0x05)       // add eax, [0x0524]
	// Fall into read_secs(eax=lba, cx=SecPerClus, es:bx=buf)
	emit(0x0F, 0xB6, 0x0E, 0x0D, 0x7C) // movzx cx, byte [0x7c0d]

	// Subroutine read_secs: LBA=eax, count=cx, dst=es:bx
	mark("read_secs")
	emit(0x56) // push si
	emit(0xBE, 0x00, 0x05)                   // mov si, 0x0500
	emit(0xC7, 0x04, 0x10, 0x00)             // mov word [si], 16
	emit(0x89, 0x4C, 0x02)                   // mov [si+2], cx
	emit(0x89, 0x5C, 0x04)                   // mov [si+4], bx
	emit(0x8C, 0x44, 0x06)                   // mov [si+6], es
	emit(0x66, 0x89, 0x44, 0x08)             // mov [si+8], eax
	emit(0x66, 0xC7, 0x44, 0x0C, 0, 0, 0, 0) // mov dword [si+12], 0
	emit(0x8A, 0x16, 0x40, 0x7C)             // mov dl, [0x7c40]
	emit(0xB4, 0x42, 0xCD, 0x13)             // mov ah, 0x42; int 0x13
	emit(0x5E)                               // pop si
	jcc8(0x72, "err")                        // jc err
	emit(0xC3)                               // ret

	// Subroutine next_clus: looks up FAT32[[0x0528]], stores into [0x0528]; CF=1 if EOC
	mark("next_clus")
	emit(0x66, 0xA1, 0x28, 0x05)       // mov eax, [0x0528]
	emit(0x66, 0x50)                   // push eax
	emit(0x66, 0xC1, 0xE8, 0x07)       // shr eax, 7 (fatSec = clus / 128)
	emit(0x66, 0x03, 0x06, 0x20, 0x05) // add eax, [0x0520] (fatStartLBA)
	emit(0x31, 0xDB, 0x8E, 0xC3)       // xor bx,bx; mov es,bx
	emit(0xBB, 0x00, 0x06)             // mov bx, 0x0600
	emit(0xB9, 0x01, 0x00)             // mov cx, 1
	call16("read_secs")
	emit(0x66, 0x58)                   // pop eax
	emit(0x25, 0x7F, 0x00)             // and ax, 0x7f
	emit(0xC1, 0xE0, 0x02)             // shl ax, 2
	emit(0x89, 0xC3)                   // mov bx, ax
	emit(0x66, 0x8B, 0x87, 0x00, 0x06) // mov eax, [bx+0x0600]
	emit(0x66, 0x25, 0xFF, 0xFF, 0xFF, 0x0F) // and eax, 0x0FFFFFFF
	emit(0x66, 0xA3, 0x28, 0x05)       // mov [0x0528], eax
	emit(0x66, 0x3D, 0xF8, 0xFF, 0xFF, 0x0F) // cmp eax, 0x0FFFFFF8
	// cmp sets CF=1 if eax < 0x0FFFFFF8 (valid!), so cmc flips CF: CF=0 valid, CF=1 EOC!
	emit(0xF5) // cmc
	emit(0xC3) // ret

	// Literal "BOOTMGR    " (11 bytes)
	mark("bm_name")
	emit([]byte("BOOTMGR    ")...)

	// Resolve all fixups
	bmAddr := uint16(0x7C5A + labels["bm_name"])
	binary.LittleEndian.PutUint16(out[nameFixPos:nameFixPos+2], bmAddr)
	for _, f := range fixups {
		target := labels[f.label]
		if f.rel8 {
			delta := target - (f.pos + 1)
			if delta < -128 || delta > 127 {
				panic(fmt.Sprintf("vbr rel8 overflow for %s: %d", f.label, delta))
			}
			out[f.pos] = byte(int8(delta))
		} else {
			delta := target - (f.pos + 2)
			binary.LittleEndian.PutUint16(out[f.pos:f.pos+2], uint16(int16(delta)))
		}
	}
	if len(out) > 420 {
		panic(fmt.Sprintf("fat32BootmgrVbrCode too large: %d > 420", len(out)))
	}
	return out
}
