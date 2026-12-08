package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sort"
	"strings"
	"syscall"
	"time"
	"unicode"
	"unicode/utf16"
)

// ==================== Zero-Copy Virtual exFAT 1.00 Engine ====================
//
// Synthesizes a 100% Microsoft exFAT Specification 1.00 compliant virtual partition
// and optional standalone MBR USB-HDD from ANY local directory on Android:
//   - Full 64-bit file sizes (>4 GiB ISOs / archives supported natively!)
//   - Zero copying, zero temporary files, O(log N) on-the-fly FAT & Allocation Bitmap
//   - Every file allocated in ONE 100% contiguous cluster run (ideal for Ventoy!)
//   - Valid Main + Backup Boot Regions, Extended Boot Signatures, Boot Checksum,
//     compressed BMP Up-Case Table, UTF-16LE NameHash, and Directory Entry SetChecksum.

const (
	exfatBytesPerSec      = 512
	exfatBytesPerSecShift = 9
	exfatDefaultStartLBA  = 2048
	exfatFatOffset        = 24 // Sectors 0..11 Main Boot + Sectors 12..23 Backup Boot
	exfatMinClusters      = 4096
)

type exfatRunKind uint8

const (
	exfatRunBitmap exfatRunKind = 1
	exfatRunUpcase exfatRunKind = 2
	exfatRunDir    exfatRunKind = 3
	exfatRunFile   exfatRunKind = 4
)

type exfatRun struct {
	StartClus uint32
	NumClus   uint32
	Kind      exfatRunKind
	BufOff    int64 // offset into dirData (or 0 for bitmap/upcase/file)
	FileIdx   int   // HostTree.Files index for exfatRunFile
}

// VirtualExFATPartition synthesizes a raw exFAT partition (relative offset 0 = VBR)
// that can be embedded at any start LBA inside a standalone MBR disk OR Ventoy Partition 1.
type VirtualExFATPartition struct {
	tree *HostTree
	pool *HostFilePool

	volLabel          string
	partStartLBA      uint64
	extraFreeBytes    int64
	secPerClusShift   uint8
	secPerClus        uint32
	clusterBytes      int64
	fatLength         uint32
	clusterHeapOffset uint32
	clusterCount      uint32
	usedClusters      uint32
	partSectors       uint64
	volSerial         uint32

	bitmapStartClus uint32
	bitmapBytes     uint64
	upcaseStartClus uint32
	upcaseBytes     []byte
	upcaseChecksum  uint32
	rootStartClus   uint32

	bootRegion [12 * 512]byte // Sectors 0..11 (Backup Sectors 12..23 are identical!)
	dirData    []byte
	runs       []exfatRun // strictly sorted, non-overlapping, every run is a complete contiguous chain
}

// ==================== exFAT Checksum & Up-Case Table Helpers ====================

var (
	exfatUpcaseOnce  syncOnceUpcase
	exfatUpcaseMap   [65536]uint16
	exfatUpcaseBytes []byte
	exfatUpcaseSum   uint32
)

type syncOnceUpcase struct {
	done bool
}

func initExfatUpcase() {
	if exfatUpcaseOnce.done {
		return
	}
	for i := 0; i < 65536; i++ {
		r := rune(i)
		if i >= 0xD800 && i <= 0xDFFF {
			exfatUpcaseMap[i] = uint16(i)
			continue
		}
		up := unicode.ToUpper(r)
		if up >= 0 && up <= 0xFFFF && !(up >= 0xD800 && up <= 0xDFFF) {
			exfatUpcaseMap[i] = uint16(up)
		} else {
			exfatUpcaseMap[i] = uint16(i)
		}
	}

	// Build Microsoft exFAT compressed Up-Case Table (Section 7.2.2):
	// Identity runs of >= 3 consecutive code points are compressed as [0xFFFF, uint16(runLen)].
	out := make([]byte, 0, 6144)
	appendU16 := func(v uint16) {
		out = append(out, byte(v&0xFF), byte(v>>8))
	}

	i := 0
	for i < 65536 {
		if exfatUpcaseMap[i] == uint16(i) {
			runStart := i
			for i < 65536 && exfatUpcaseMap[i] == uint16(i) && (i-runStart) < 0xFFFF {
				i++
			}
			runLen := i - runStart
			if runLen >= 3 {
				appendU16(0xFFFF)
				appendU16(uint16(runLen))
			} else {
				for k := runStart; k < i; k++ {
					appendU16(exfatUpcaseMap[k])
				}
			}
		} else {
			appendU16(exfatUpcaseMap[i])
			i++
		}
	}

	exfatUpcaseBytes = out
	exfatUpcaseSum = exfatTableChecksum(out)
	exfatUpcaseOnce.done = true
}

func exfatBootChecksum(sectors0to10 []byte) uint32 {
	var sum uint32
	for i, b := range sectors0to10 {
		if i == 106 || i == 107 || i == 112 {
			continue
		}
		sum = ((sum & 1) << 31) | (sum >> 1)
		sum += uint32(b)
	}
	return sum
}

func exfatTableChecksum(data []byte) uint32 {
	var sum uint32
	for _, b := range data {
		sum = ((sum & 1) << 31) | (sum >> 1)
		sum += uint32(b)
	}
	return sum
}

func exfatEntrySetChecksum(entrySet []byte) uint16 {
	var sum uint16
	for i, b := range entrySet {
		if i == 2 || i == 3 {
			continue
		}
		sum = ((sum & 1) << 15) | (sum >> 1)
		sum += uint16(b)
	}
	return sum
}

func exfatNameHash(name string) uint16 {
	u16 := utf16.Encode([]rune(name))
	var hash uint16
	for _, ch := range u16 {
		up := exfatUpcaseMap[ch]
		lo := byte(up & 0xFF)
		hi := byte(up >> 8)
		hash = (((hash & 1) << 15) | (hash >> 1)) + uint16(lo)
		hash = (((hash & 1) << 15) | (hash >> 1)) + uint16(hi)
	}
	return hash
}

func encodeDosTimestamp(t time.Time) uint32 {
	if t.IsZero() || t.Year() < 1980 {
		t = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	utc := t.UTC()
	year := utc.Year() - 1980
	if year < 0 {
		year = 0
	}
	if year > 127 {
		year = 127
	}
	dosDate := uint16((year << 9) | (int(utc.Month()) << 5) | utc.Day())
	dosTime := uint16((utc.Hour() << 11) | (utc.Minute() << 5) | (utc.Second() / 2))
	return (uint32(dosDate) << 16) | uint32(dosTime)
}

func formatExfatLabel(label string) string {
	label = strings.TrimSpace(label)
	if label == "" {
		return "GhostPort"
	}
	u16 := utf16.Encode([]rune(label))
	if len(u16) > 11 {
		u16 = u16[:11]
	}
	return string(utf16.Decode(u16))
}

// ==================== VirtualExFATPartition Construction ====================

func NewVirtualExFATPartition(tree *HostTree, pool *HostFilePool, partStartLBA uint64, volLabel string) (*VirtualExFATPartition, error) {
	return NewVirtualExFATPartitionWithOpts(tree, pool, partStartLBA, volLabel, 0)
}

func NewVirtualExFATPartitionWithOpts(tree *HostTree, pool *HostFilePool, partStartLBA uint64, volLabel string, extraFreeBytes int64) (*VirtualExFATPartition, error) {
	initExfatUpcase()

	// Pick cluster size: 32 KiB (64 sectors) up to 32 GiB; 128 KiB (256 sectors) for huge folders
	shift := uint8(6) // 2^6 = 64 sectors = 32 KiB
	if tree.TotalBytes+extraFreeBytes > 32*1024*1024*1024 {
		shift = 8 // 2^8 = 256 sectors = 128 KiB
	}
	secPerClus := uint32(1) << shift
	clusBytes := int64(secPerClus) * exfatBytesPerSec

	if volLabel == "" {
		volLabel = tree.VolumeLabel
	}
	volLabel = formatExfatLabel(volLabel)

	h := sha256.Sum256([]byte("ghostport-exfat:" + tree.RootPath + ":" + volLabel))
	serial := binary.LittleEndian.Uint32(h[:4])
	if serial == 0 {
		serial = 0x20260501
	}

	p := &VirtualExFATPartition{
		tree:            tree,
		pool:            pool,
		volLabel:        volLabel,
		partStartLBA:    partStartLBA,
		extraFreeBytes:  extraFreeBytes,
		secPerClusShift: shift,
		secPerClus:      secPerClus,
		clusterBytes:    clusBytes,
		volSerial:       serial,
		upcaseBytes:     exfatUpcaseBytes,
		upcaseChecksum:  exfatUpcaseSum,
	}
	if err := p.buildLayout(); err != nil {
		return nil, err
	}
	return p, nil
}

func (p *VirtualExFATPartition) buildLayout() error {
	clusBytes := p.clusterBytes

	// First pass: estimate cluster count so we know exact Allocation Bitmap cluster size!
	var estDirClus uint64
	var estFileClus uint64

	var countDir func(n *HostNode, isRoot bool)
	countDir = func(n *HostNode, isRoot bool) {
		entries := 0
		if isRoot {
			entries += 3 // VolumeLabel (0x83) + AllocBitmap (0x81) + UpCase (0x82)
		}
		for _, ch := range n.Children {
			u16Len := len(utf16.Encode([]rune(ch.Name)))
			if u16Len > 255 {
				u16Len = 255
			}
			nameEntries := (u16Len + 14) / 15
			if nameEntries == 0 {
				nameEntries = 1
			}
			entries += 2 + nameEntries // 0x85 + 0xC0 + N*0xC1
		}
		byteLen := int64(entries+1) * 32 // +1 guarantees trailing 0x00 end-of-directory marker
		c := uint64((byteLen + clusBytes - 1) / clusBytes)
		if c == 0 {
			c = 1
		}
		estDirClus += c
		for _, ch := range n.Children {
			if ch.IsDir {
				countDir(ch, false)
			} else if ch.Size > 0 {
				estFileClus += uint64((ch.Size + clusBytes - 1) / clusBytes)
			}
		}
	}
	countDir(p.tree.Root, true)

	upcaseClus := uint64((int64(len(p.upcaseBytes)) + clusBytes - 1) / clusBytes)
	if upcaseClus == 0 {
		upcaseClus = 1
	}

	// Converge Allocation Bitmap size (usually 1 iteration; 2 max)
	extraClus := uint64(256)
	if p.extraFreeBytes > 0 {
		want := uint64((p.extraFreeBytes + clusBytes - 1) / clusBytes)
		if want > extraClus {
			extraClus = want
		}
	}
	var bitmapClus uint64 = 1
	var totalClusters uint32
	for iter := 0; iter < 4; iter++ {
		used := bitmapClus + upcaseClus + estDirClus + estFileClus
		tot := used + extraClus
		if tot < exfatMinClusters {
			tot = exfatMinClusters
		}
		// Keep MBR Partition 1 sector count within 32-bit MBR limit (< 2 TiB)
		maxClusMBR := (uint64(0xFFFF0000) - 65536) / uint64(p.secPerClus)
		if tot > maxClusMBR {
			tot = maxClusMBR
		}
		if tot > 0xFFFFFFF0 {
			return fmt.Errorf("virtual exFAT cluster count overflow")
		}
		totalClusters = uint32(tot)
		bmBytes := (uint64(totalClusters) + 7) / 8
		needBmClus := (bmBytes + uint64(clusBytes) - 1) / uint64(clusBytes)
		if needBmClus == 0 {
			needBmClus = 1
		}
		if needBmClus == bitmapClus {
			break
		}
		bitmapClus = needBmClus
	}

	// Now assign exact cluster numbers in deterministic order:
	//   Cluster 2: Allocation Bitmap
	//   Cluster 2 + bitmapClus: Up-Case Table
	//   Next: All directories (Root first)
	//   Next: All regular files (100% contiguous single-run per file!)
	nextClus := uint32(2)

	p.bitmapStartClus = nextClus
	p.bitmapBytes = (uint64(totalClusters) + 7) / 8
	p.runs = append(p.runs, exfatRun{
		StartClus: nextClus,
		NumClus:   uint32(bitmapClus),
		Kind:      exfatRunBitmap,
		FileIdx:   -1,
	})
	nextClus += uint32(bitmapClus)

	p.upcaseStartClus = nextClus
	p.runs = append(p.runs, exfatRun{
		StartClus: nextClus,
		NumClus:   uint32(upcaseClus),
		Kind:      exfatRunUpcase,
		FileIdx:   -1,
	})
	nextClus += uint32(upcaseClus)

	type dirRec struct {
		node      *HostNode
		isRoot    bool
		startClus uint32
		numClus   uint32
		bufOff    int64
	}
	var dirs []*dirRec
	dirMap := make(map[*HostNode]*dirRec)
	var allFiles []*HostNode

	var collectDirs func(n *HostNode, isRoot bool)
	collectDirs = func(n *HostNode, isRoot bool) {
		entries := 0
		if isRoot {
			entries += 3
		}
		for _, ch := range n.Children {
			u16Len := len(utf16.Encode([]rune(ch.Name)))
			if u16Len > 255 {
				u16Len = 255
			}
			nameEntries := (u16Len + 14) / 15
			if nameEntries == 0 {
				nameEntries = 1
			}
			entries += 2 + nameEntries
		}
		byteLen := int64(entries+1) * 32
		numClus := uint32((byteLen + clusBytes - 1) / clusBytes)
		if numClus == 0 {
			numClus = 1
		}
		bufOff := int64(len(p.dirData))
		p.dirData = append(p.dirData, make([]byte, int64(numClus)*clusBytes)...)
		p.runs = append(p.runs, exfatRun{
			StartClus: nextClus,
			NumClus:   numClus,
			Kind:      exfatRunDir,
			BufOff:    bufOff,
			FileIdx:   -1,
		})
		dr := &dirRec{
			node:      n,
			isRoot:    isRoot,
			startClus: nextClus,
			numClus:   numClus,
			bufOff:    bufOff,
		}
		dirs = append(dirs, dr)
		dirMap[n] = dr
		if isRoot {
			p.rootStartClus = nextClus
		}
		nextClus += numClus

		for _, ch := range n.Children {
			if ch.IsDir {
				collectDirs(ch, false)
			} else {
				allFiles = append(allFiles, ch)
			}
		}
	}
	collectDirs(p.tree.Root, true)

	fileStartClus := make(map[*HostNode]uint32, len(allFiles))
	for _, f := range allFiles {
		if f.Size <= 0 {
			fileStartClus[f] = 0
			continue
		}
		numClus := uint32((f.Size + clusBytes - 1) / clusBytes)
		fileStartClus[f] = nextClus
		p.runs = append(p.runs, exfatRun{
			StartClus: nextClus,
			NumClus:   numClus,
			Kind:      exfatRunFile,
			FileIdx:   f.FileIdx,
		})
		nextClus += numClus
	}

	p.usedClusters = nextClus - 2
	if p.usedClusters > totalClusters {
		totalClusters = p.usedClusters + 256
	}
	p.clusterCount = totalClusters

	// Serialize all directory clusters now that every child's FirstCluster is finalized
	for _, dr := range dirs {
		buf := p.dirData[dr.bufOff : dr.bufOff+int64(dr.numClus)*clusBytes]
		off := 0
		if dr.isRoot {
			// 1. Volume Label (0x83)
			u16Lab := utf16.Encode([]rune(p.volLabel))
			if len(u16Lab) > 11 {
				u16Lab = u16Lab[:11]
			}
			buf[off] = 0x83
			buf[off+1] = byte(len(u16Lab))
			for i, u := range u16Lab {
				binary.LittleEndian.PutUint16(buf[off+2+i*2:off+4+i*2], u)
			}
			off += 32

			// 2. Allocation Bitmap (0x81)
			buf[off] = 0x81
			buf[off+1] = 0x00 // First Allocation Bitmap
			binary.LittleEndian.PutUint32(buf[off+20:off+24], p.bitmapStartClus)
			binary.LittleEndian.PutUint64(buf[off+24:off+32], p.bitmapBytes)
			off += 32

			// 3. Up-Case Table (0x82)
			buf[off] = 0x82
			binary.LittleEndian.PutUint32(buf[off+4:off+8], p.upcaseChecksum)
			binary.LittleEndian.PutUint32(buf[off+20:off+24], p.upcaseStartClus)
			binary.LittleEndian.PutUint64(buf[off+24:off+32], uint64(len(p.upcaseBytes)))
			off += 32
		}

		for _, ch := range dr.node.Children {
			u16Name := utf16.Encode([]rune(ch.Name))
			if len(u16Name) > 255 {
				u16Name = u16Name[:255]
			}
			nameEntries := (len(u16Name) + 14) / 15
			if nameEntries == 0 {
				nameEntries = 1
			}
			setLen := (2 + nameEntries) * 32
			es := buf[off : off+setLen]

			var firstClus uint32
			var dataLen uint64
			var attr uint16
			if ch.IsDir {
				childDir := dirMap[ch]
				firstClus = childDir.startClus
				dataLen = uint64(childDir.numClus) * uint64(clusBytes)
				attr = 0x0010 // Directory
			} else {
				firstClus = fileStartClus[ch]
				dataLen = uint64(ch.Size)
				attr = 0x0020 // Archive (keep writable bit clear or set 0x20 so Ventoy/OS tools never balk)
			}

			dosTs := encodeDosTimestamp(ch.ModTime)

			// 0x85 File Directory Entry
			es[0] = 0x85
			es[1] = byte(1 + nameEntries) // SecondaryCount
			binary.LittleEndian.PutUint16(es[4:6], attr)
			binary.LittleEndian.PutUint32(es[8:12], dosTs)  // CreateTimestamp
			binary.LittleEndian.PutUint32(es[12:16], dosTs) // LastModifiedTimestamp
			binary.LittleEndian.PutUint32(es[16:20], dosTs) // LastAccessedTimestamp
			es[22] = 0x80                                   // CreateUtcOffset (UTC+0 valid)
			es[23] = 0x80                                   // LastModifiedUtcOffset
			es[24] = 0x80                                   // LastAccessedUtcOffset

			// 0xC0 Stream Extension Directory Entry
			st := es[32:64]
			st[0] = 0xC0
			st[1] = 0x01 // AllocationPossible=1, NoFatChain=0 (full FAT chain present & contiguous!)
			st[3] = byte(len(u16Name))
			binary.LittleEndian.PutUint16(st[4:6], exfatNameHash(ch.Name))
			binary.LittleEndian.PutUint64(st[8:16], dataLen) // ValidDataLength
			binary.LittleEndian.PutUint32(st[20:24], firstClus)
			binary.LittleEndian.PutUint64(st[24:32], dataLen) // DataLength

			// 0xC1 File Name Directory Entries (15 UTF-16LE chars each)
			for ni := 0; ni < nameEntries; ni++ {
				ne := es[64+ni*32 : 96+ni*32]
				ne[0] = 0xC1
				ne[1] = 0x00 // GeneralSecondaryFlags = 0
				startChar := ni * 15
				for ci := 0; ci < 15 && startChar+ci < len(u16Name); ci++ {
					binary.LittleEndian.PutUint16(ne[2+ci*2:4+ci*2], u16Name[startChar+ci])
				}
			}

			// Compute exact 16-bit SetChecksum across the entire entry set (skipping bytes 2..3)
			csum := exfatEntrySetChecksum(es)
			binary.LittleEndian.PutUint16(es[2:4], csum)

			off += setLen
		}
	}

	// Compute FAT geometry & align ClusterHeapOffset to secPerClus (clean 32 KiB / 128 KiB alignment)
	fatEntries := uint64(p.clusterCount) + 2
	p.fatLength = uint32((fatEntries*4 + exfatBytesPerSec - 1) / exfatBytesPerSec)
	rawHeapOff := uint32(exfatFatOffset) + p.fatLength
	align := p.secPerClus
	if align < 8 {
		align = 8
	}
	p.clusterHeapOffset = ((rawHeapOff + align - 1) / align) * align

	partSecs := uint64(p.clusterHeapOffset) + uint64(p.clusterCount)*uint64(p.secPerClus)
	// Align partition length to 8 sectors (4 KiB) — required by Ventoy for Partition 2 alignment!
	if rem := partSecs % 8; rem != 0 {
		partSecs += 8 - rem
	}
	p.partSectors = partSecs

	p.buildBootRegion()
	return nil
}

func (p *VirtualExFATPartition) buildBootRegion() {
	clear(p.bootRegion[:])

	// Sector 0: Main Boot Sector
	b := p.bootRegion[0:512]
	b[0] = 0xEB
	b[1] = 0x76
	b[2] = 0x90
	copy(b[3:11], "EXFAT   ")
	// Bytes 11..63 MUST be zero
	binary.LittleEndian.PutUint64(b[64:72], p.partStartLBA)
	binary.LittleEndian.PutUint64(b[72:80], p.partSectors)
	binary.LittleEndian.PutUint32(b[80:84], exfatFatOffset)
	binary.LittleEndian.PutUint32(b[84:88], p.fatLength)
	binary.LittleEndian.PutUint32(b[88:92], p.clusterHeapOffset)
	binary.LittleEndian.PutUint32(b[92:96], p.clusterCount)
	binary.LittleEndian.PutUint32(b[96:100], p.rootStartClus)
	binary.LittleEndian.PutUint32(b[100:104], p.volSerial)
	binary.LittleEndian.PutUint16(b[104:106], 0x0100) // exFAT 1.00
	binary.LittleEndian.PutUint16(b[106:108], 0x0000) // VolumeFlags
	b[108] = exfatBytesPerSecShift
	b[109] = p.secPerClusShift
	b[110] = 1    // NumberOfFats
	b[111] = 0x80 // DriveSelect
	pct := uint64(0)
	if p.clusterCount > 0 {
		pct = (uint64(p.usedClusters) * 100) / uint64(p.clusterCount)
		if pct > 100 {
			pct = 100
		}
	}
	b[112] = byte(pct)
	b[510] = 0x55
	b[511] = 0xAA

	// Sectors 1..8: Extended Boot Sectors (signature 0x00, 0x00, 0x55, 0xAA at bytes 508..511)
	for s := 1; s <= 8; s++ {
		eb := p.bootRegion[s*512 : (s+1)*512]
		eb[510] = 0x55
		eb[511] = 0xAA
	}
	// Sectors 9..10: OEM Parameters + Reserved (all zeros)

	// Sector 11: Main Boot Checksum (32-bit checksum over sectors 0..10 repeated 128 times)
	csum := exfatBootChecksum(p.bootRegion[0 : 11*512])
	csSec := p.bootRegion[11*512 : 12*512]
	for i := 0; i < 128; i++ {
		binary.LittleEndian.PutUint32(csSec[i*4:i*4+4], csum)
	}
}

func (p *VirtualExFATPartition) fatEntry(clus uint32) uint32 {
	if clus == 0 {
		return 0xFFFFFFF8
	}
	if clus == 1 {
		return 0xFFFFFFFF
	}
	idx := sort.Search(len(p.runs), func(i int) bool { return p.runs[i].StartClus > clus }) - 1
	if idx < 0 {
		return 0
	}
	r := p.runs[idx]
	end := r.StartClus + r.NumClus - 1
	if clus > end {
		return 0
	}
	if clus == end {
		return 0xFFFFFFFF
	}
	return clus + 1
}

func (p *VirtualExFATPartition) readFATSector(sec []byte, fatSec uint32) {
	base := fatSec * 128
	for i := uint32(0); i < 128; i++ {
		binary.LittleEndian.PutUint32(sec[i*4:i*4+4], p.fatEntry(base+i))
	}
}

func (p *VirtualExFATPartition) readBitmapRange(dst []byte, bmOff int64) {
	used := uint64(p.usedClusters)
	for i := range dst {
		bitBase := uint64(bmOff+int64(i)) * 8
		if bitBase >= used {
			dst[i] = 0
		} else if bitBase+8 <= used {
			dst[i] = 0xFF
		} else {
			rem := used - bitBase
			dst[i] = byte((1 << rem) - 1)
		}
	}
}

// ReadAt reads from partition-relative byte offset relOff (0 = exFAT VBR).
func (p *VirtualExFATPartition) ReadAt(buf []byte, relOff int64) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	partBytes := int64(p.partSectors) * exfatBytesPerSec
	if relOff < 0 {
		return 0, fmt.Errorf("negative exFAT offset %d", relOff)
	}
	if relOff >= partBytes {
		clear(buf)
		return len(buf), nil
	}

	heapStartByte := int64(p.clusterHeapOffset) * exfatBytesPerSec
	done := 0
	for done < len(buf) {
		cur := relOff + int64(done)
		if cur >= partBytes {
			clear(buf[done:])
			return len(buf), nil
		}

		// Fast path: Cluster Heap
		if cur >= heapStartByte {
			relHeap := cur - heapStartByte
			clus := uint32(relHeap/p.clusterBytes) + 2
			inClus := relHeap % p.clusterBytes
			remain := len(buf) - done

			idx := sort.Search(len(p.runs), func(i int) bool { return p.runs[i].StartClus > clus }) - 1
			if idx < 0 || clus >= p.runs[idx].StartClus+p.runs[idx].NumClus {
				zeroLen := remain
				if idx+1 < len(p.runs) {
					nextByte := int64(p.runs[idx+1].StartClus-2) * p.clusterBytes
					if gap := nextByte - relHeap; gap < int64(zeroLen) {
						zeroLen = int(gap)
					}
				}
				if cur+int64(zeroLen) > partBytes {
					zeroLen = int(partBytes - cur)
				}
				clear(buf[done : done+zeroLen])
				done += zeroLen
				continue
			}

			r := p.runs[idx]
			offInRun := int64(clus-r.StartClus)*p.clusterBytes + inClus
			runAvail := int64(r.NumClus)*p.clusterBytes - offInRun
			chunk := remain
			if int64(chunk) > runAvail {
				chunk = int(runAvail)
			}

			switch r.Kind {
			case exfatRunBitmap:
				p.readBitmapRange(buf[done:done+chunk], offInRun)
			case exfatRunUpcase:
				upLen := int64(len(p.upcaseBytes))
				if offInRun >= upLen {
					clear(buf[done : done+chunk])
				} else {
					copyEnd := offInRun + int64(chunk)
					if copyEnd > upLen {
						n := int(upLen - offInRun)
						copy(buf[done:done+n], p.upcaseBytes[offInRun:upLen])
						clear(buf[done+n : done+chunk])
					} else {
						copy(buf[done:done+chunk], p.upcaseBytes[offInRun:copyEnd])
					}
				}
			case exfatRunDir:
				copy(buf[done:done+chunk], p.dirData[r.BufOff+offInRun:r.BufOff+offInRun+int64(chunk)])
			case exfatRunFile:
				if _, err := p.pool.ReadFileAt(r.FileIdx, buf[done:done+chunk], offInRun); err != nil {
					return done, err
				}
			}
			done += chunk
			continue
		}

		// Metadata area (Boot Regions + FAT): 1 sector at a time
		secIdx := uint32(cur / exfatBytesPerSec)
		inSec := int(cur % exfatBytesPerSec)
		chunk := len(buf) - done
		if maxSec := exfatBytesPerSec - inSec; chunk > maxSec {
			chunk = maxSec
		}

		var sec [512]byte
		switch {
		case secIdx < 12:
			copy(sec[:], p.bootRegion[secIdx*512:(secIdx+1)*512])
		case secIdx < 24:
			bIdx := secIdx - 12
			copy(sec[:], p.bootRegion[bIdx*512:(bIdx+1)*512])
		case secIdx >= exfatFatOffset && secIdx < exfatFatOffset+p.fatLength:
			p.readFATSector(sec[:], secIdx-exfatFatOffset)
		}
		copy(buf[done:done+chunk], sec[inSec:inSec+chunk])
		done += chunk
	}
	return len(buf), nil
}

// ==================== Standalone MBR + Virtual exFAT USB-HDD Backend ====================

type VirtualExFATBackend struct {
	part         *VirtualExFATPartition
	pool         *HostFilePool
	totalSectors uint64
	mbrSector    [512]byte
}

func NewVirtualExFATDirBackend(dirPath string) (*VirtualExFATBackend, error) {
	return NewVirtualExFATDirBackendWithOpts(dirPath, 0)
}

func NewVirtualExFATDirBackendWithOpts(dirPath string, extraFreeBytes int64) (*VirtualExFATBackend, error) {
	tree, err := ScanHostDir(dirPath)
	if err != nil {
		return nil, err
	}
	pool := NewHostFilePool(tree.Files)
	part, err := NewVirtualExFATPartitionWithOpts(tree, pool, exfatDefaultStartLBA, tree.VolumeLabel, extraFreeBytes)
	if err != nil {
		_ = pool.Close()
		return nil, err
	}

	b := &VirtualExFATBackend{
		part:         part,
		pool:         pool,
		totalSectors: exfatDefaultStartLBA + part.partSectors,
	}
	b.buildMBR()
	return b, nil
}

func (b *VirtualExFATBackend) buildMBR() {
	clear(b.mbrSector[:])
	copy(b.mbrSector[0:], mbrBootCode)
	binary.LittleEndian.PutUint32(b.mbrSector[440:444], b.part.volSerial)

	p := b.mbrSector[446:462]
	p[0] = 0x00 // Non-bootable data partition
	p[1] = 0x20
	p[2] = 0x21
	p[3] = 0x00
	p[4] = 0x07 // NTFS / exFAT
	p[5] = 0xFE
	p[6] = 0xFF
	p[7] = 0xFF
	binary.LittleEndian.PutUint32(p[8:12], exfatDefaultStartLBA)
	partSecs32 := uint32(0xFFFFFFFF)
	if b.part.partSectors < 0xFFFFFFFF {
		partSecs32 = uint32(b.part.partSectors)
	}
	binary.LittleEndian.PutUint32(p[12:16], partSecs32)

	b.mbrSector[510] = 0x55
	b.mbrSector[511] = 0xAA
}

func (b *VirtualExFATBackend) BlockSize() uint32 { return exfatBytesPerSec }
func (b *VirtualExFATBackend) NumBlocks() uint64 { return b.totalSectors }
func (b *VirtualExFATBackend) TotalBytes() int64 { return int64(b.totalSectors) * exfatBytesPerSec }
func (b *VirtualExFATBackend) ReadOnly() bool    { return true }
func (b *VirtualExFATBackend) IsOptical() bool   { return false }
func (b *VirtualExFATBackend) ModeName() string  { return "exFAT-DIR" }
func (b *VirtualExFATBackend) Sync() error       { return nil }
func (b *VirtualExFATBackend) Close() error      { return b.pool.Close() }

func (b *VirtualExFATBackend) WriteAt(_ []byte, _ int64) (int, error) {
	return 0, syscall.EROFS
}

func (b *VirtualExFATBackend) ReadAt(buf []byte, off int64) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, fmt.Errorf("negative read offset %d", off)
	}
	partStartByte := int64(exfatDefaultStartLBA) * exfatBytesPerSec
	if off >= partStartByte {
		return b.part.ReadAt(buf, off-partStartByte)
	}

	done := 0
	for done < len(buf) {
		cur := off + int64(done)
		if cur >= partStartByte {
			n, err := b.part.ReadAt(buf[done:], cur-partStartByte)
			return done + n, err
		}
		if cur < 512 {
			take := 512 - int(cur)
			if rem := len(buf) - done; take > rem {
				take = rem
			}
			copy(buf[done:done+take], b.mbrSector[cur:cur+int64(take)])
			done += take
		} else {
			take := int(partStartByte - cur)
			if rem := len(buf) - done; take > rem {
				take = rem
			}
			clear(buf[done : done+take])
			done += take
		}
	}
	return len(buf), nil
}
