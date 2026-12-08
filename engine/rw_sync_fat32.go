package main

import (
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf16"
)

// ==================== Writable Virtual FAT32 (ISO CoW + Folder Write-Back) ====================

// NewWritableVirtualFAT32ISOBackend creates a writable Virtual FAT32 USB-HDD from a read-only ISO.
// Writes go into a 512 MiB-headroom disk-backed sparse CoW overlay (ephemeral — original ISO is never modified).
func NewWritableVirtualFAT32ISOBackend(isoPath string) (*WritableVirtualBackend, error) {
	const isoScratchBytes = 512 * 1024 * 1024 // 512 MiB free scratch space for WinPE/autounattend/logs
	base, err := NewVirtualFAT32BackendWithOpts(isoPath, isoScratchBytes, true)
	if err != nil {
		return nil, err
	}
	wb, err := NewEphemeralWritableBackend(base, base.ModeName()+"-RW")
	if err != nil {
		_ = base.Close()
		return nil, err
	}
	return wb, nil
}

// NewWritableVirtualFAT32DirBackend maps ANY local directory as a fully WRITABLE Virtual FAT32 USB drive.
// Writes from Windows / macOS / Linux succeed immediately via the SparseBlockOverlay and are atomically
// synchronized back into dirPath on SYNCHRONIZE CACHE, 1.5s write idle, Eject, or Close!
func NewWritableVirtualFAT32DirBackend(dirPath string) (*WritableVirtualBackend, error) {
	freeBytes := calcWritableFreeBytes(dirPath, 32*1024*1024*1024)
	return NewWritableVirtualFAT32DirBackendWithFree(dirPath, freeBytes)
}

func NewWritableVirtualFAT32DirBackendWithFree(dirPath string, extraFreeBytes int64) (*WritableVirtualBackend, error) {
	base, err := NewVirtualFAT32DirBackendWithOpts(dirPath, extraFreeBytes, true)
	if err != nil {
		return nil, err
	}
	initClus := collectInitialFAT32FileClus(base)
	partStartByte := int64(vfatPartStartLBA) * vfatBytesPerSec
	dataStartByte := int64(base.dataStartLBA) * vfatBytesPerSec

	clusToByte := func(clus uint32) int64 {
		return dataStartByte + int64(clus-2)*base.clusterBytes
	}
	parser := func(ov *SparseBlockOverlay) (map[string]*virtFsEntry, error) {
		return parseFAT32Tree(ov, partStartByte)
	}

	wb, err := NewFolderWritableBackend(
		base,
		base.hostTree,
		base.hostPool,
		"FAT32-DIR-RW",
		base.clusterBytes,
		clusToByte,
		parser,
		initClus,
	)
	if err != nil {
		_ = base.Close()
		return nil, err
	}
	return wb, nil
}

func collectInitialFAT32FileClus(v *VirtualFAT32Backend) map[string]uint32 {
	out := make(map[string]uint32)
	if v.hostTree == nil {
		return out
	}
	// Map HostFilePool index -> start cluster from v.runs
	idxToClus := make(map[int]uint32, len(v.hostTree.Files))
	for _, r := range v.runs {
		if r.Kind == runHostFile {
			idxToClus[r.FileIdx] = r.StartClus
		}
	}
	var walk func(n *HostNode, prefix string)
	walk = func(n *HostNode, prefix string) {
		for _, ch := range n.Children {
			rel := ch.Name
			if prefix != "" {
				rel = prefix + "/" + ch.Name
			}
			if ch.IsDir {
				walk(ch, rel)
			} else {
				if fc, ok := idxToClus[ch.FileIdx]; ok {
					out[strings.ToLower(rel)] = fc
				}
			}
		}
	}
	walk(v.hostTree.Root, "")
	return out
}

// ==================== Full FAT32 Filesystem Parser (LFN + 8.3 + FAT1 Chains) ====================

type fat32Reader struct {
	ov           *SparseBlockOverlay
	partStart    int64
	bytesPerSec  int64
	secPerClus   int64
	clusterBytes int64
	fat1Start    int64
	dataStart    int64
	rootClus     uint32
	maxClus      uint32
	fatCache     map[uint32][128]uint32 // FAT sector index -> 128 FAT32 entries
}

func parseFAT32Tree(ov *SparseBlockOverlay, partStartByte int64) (map[string]*virtFsEntry, error) {
	var vbr [512]byte
	if _, err := ov.ReadAt(vbr[:], partStartByte); err != nil {
		return nil, fmt.Errorf("read FAT32 VBR: %w", err)
	}
	if vbr[510] != 0x55 || vbr[511] != 0xAA {
		return nil, fmt.Errorf("invalid FAT32 VBR signature")
	}
	bps := int64(binary.LittleEndian.Uint16(vbr[11:13]))
	spc := int64(vbr[13])
	resSecs := int64(binary.LittleEndian.Uint16(vbr[14:16]))
	numFats := int64(vbr[16])
	totSecs := int64(binary.LittleEndian.Uint32(vbr[32:36]))
	fatSecs := int64(binary.LittleEndian.Uint32(vbr[36:40]))
	rootClus := binary.LittleEndian.Uint32(vbr[44:48]) & 0x0FFFFFFF

	if bps != 512 || spc == 0 || numFats == 0 || fatSecs == 0 || rootClus < 2 {
		return nil, fmt.Errorf("invalid FAT32 BPB geometry")
	}
	dataSecs := totSecs - resSecs - numFats*fatSecs
	if dataSecs <= 0 {
		return nil, fmt.Errorf("invalid FAT32 data region")
	}
	maxClus := uint32(dataSecs/spc) + 1

	r := &fat32Reader{
		ov:           ov,
		partStart:    partStartByte,
		bytesPerSec:  bps,
		secPerClus:   spc,
		clusterBytes: bps * spc,
		fat1Start:    partStartByte + resSecs*bps,
		dataStart:    partStartByte + (resSecs+numFats*fatSecs)*bps,
		rootClus:     rootClus,
		maxClus:      maxClus,
		fatCache:     make(map[uint32][128]uint32, 64),
	}

	out := make(map[string]*virtFsEntry, 128)
	visitedDirs := make(map[uint32]bool)
	if err := r.walkDir(rootClus, "", 0, visitedDirs, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *fat32Reader) readFatEntry(clus uint32) (uint32, error) {
	secIdx := clus / 128
	entryIdx := clus % 128
	cached, ok := r.fatCache[secIdx]
	if !ok {
		var raw [512]byte
		if _, err := r.ov.ReadAt(raw[:], r.fat1Start+int64(secIdx)*512); err != nil {
			return 0, err
		}
		for i := 0; i < 128; i++ {
			cached[i] = binary.LittleEndian.Uint32(raw[i*4:i*4+4]) & 0x0FFFFFFF
		}
		r.fatCache[secIdx] = cached
	}
	return cached[entryIdx], nil
}

func (r *fat32Reader) followChain(startClus uint32, maxLen int) ([]uint32, bool) {
	if startClus < 2 || startClus > r.maxClus {
		return nil, false
	}
	chain := make([]uint32, 0, 8)
	seen := make(map[uint32]bool, 8)
	cur := startClus
	for len(chain) < maxLen {
		if cur < 2 || cur > r.maxClus || seen[cur] {
			return chain, false
		}
		seen[cur] = true
		chain = append(chain, cur)
		nxt, err := r.readFatEntry(cur)
		if err != nil {
			return chain, false
		}
		if nxt >= 0x0FFFFFF8 {
			return chain, true // clean EOC!
		}
		if nxt == 0 || nxt == 1 || nxt == 0x0FFFFFF7 {
			return chain, false
		}
		cur = nxt
	}
	return chain, false
}

type fatLfnPart struct {
	seq   int
	chars [13]uint16
}

func (r *fat32Reader) walkDir(startClus uint32, prefix string, depth int, visited map[uint32]bool, out map[string]*virtFsEntry) error {
	if depth > hostMaxDepth || visited[startClus] {
		return nil
	}
	visited[startClus] = true

	chain, ok := r.followChain(startClus, 65536)
	if !ok || len(chain) == 0 {
		return fmt.Errorf("broken FAT32 directory chain at cluster %d", startClus)
	}

	dirBuf := make([]byte, int64(len(chain))*r.clusterBytes)
	for i, clus := range chain {
		off := r.dataStart + int64(clus-2)*r.clusterBytes
		if _, err := r.ov.ReadAt(dirBuf[int64(i)*r.clusterBytes:int64(i+1)*r.clusterBytes], off); err != nil {
			return err
		}
	}

	var lfnParts []fatLfnPart
	var lfnCsum byte
	lfnValid := false

	for off := 0; off+32 <= len(dirBuf); off += 32 {
		ent := dirBuf[off : off+32]
		first := ent[0]
		if first == 0x00 {
			break // end of directory
		}
		if first == 0xE5 {
			lfnParts = nil
			lfnValid = false
			continue
		}
		attr := ent[11]
		if attr == 0x0F {
			// VFAT Long File Name entry
			seqByte := ent[0]
			seq := int(seqByte & 0x1F)
			if seq < 1 || seq > 20 {
				lfnParts = nil
				lfnValid = false
				continue
			}
			if (seqByte & 0x40) != 0 {
				lfnParts = nil
				lfnCsum = ent[13]
				lfnValid = true
			} else if !lfnValid || ent[13] != lfnCsum {
				lfnParts = nil
				lfnValid = false
				continue
			}
			var p fatLfnPart
			p.seq = seq
			extractLfnChars(ent, &p.chars)
			lfnParts = append(lfnParts, p)
			continue
		}
		if (attr & 0x08) != 0 {
			// Volume label entry
			lfnParts = nil
			lfnValid = false
			continue
		}

		var shortName [11]byte
		copy(shortName[:], ent[0:11])
		name := ""
		if lfnValid && len(lfnParts) > 0 && lfnChecksum(shortName) == lfnCsum {
			name = assembleLfn(lfnParts)
		}
		lfnParts = nil
		lfnValid = false
		if name == "" {
			name = decodeShortName(shortName, ent[12])
		}
		name = strings.TrimSpace(name)
		if name == "" || name == "." || name == ".." {
			continue
		}
		// Reject any embedded path separators
		if strings.ContainsAny(name, `/\`) {
			continue
		}

		relPath := name
		if prefix != "" {
			relPath = prefix + "/" + name
		}
		key := strings.ToLower(relPath)

		clusHi := uint32(binary.LittleEndian.Uint16(ent[20:22]))
		clusLo := uint32(binary.LittleEndian.Uint16(ent[26:28]))
		firstClus := ((clusHi << 16) | clusLo) & 0x0FFFFFFF
		size := uint64(binary.LittleEndian.Uint32(ent[28:32]))
		modTime := decodeDosDateTime(binary.LittleEndian.Uint16(ent[24:26]), binary.LittleEndian.Uint16(ent[22:24]))

		if (attr & 0x10) != 0 {
			// Subdirectory
			out[key] = &virtFsEntry{
				RelPath:   filepath.ToSlash(relPath),
				IsDir:     true,
				ModTime:   modTime,
				FirstClus: firstClus,
			}
			if firstClus >= 2 && !isHostSyncIgnoredPath(relPath) {
				if err := r.walkDir(firstClus, relPath, depth+1, visited, out); err != nil {
					return err
				}
			}
		} else {
			fe := &virtFsEntry{
				RelPath:   filepath.ToSlash(relPath),
				IsDir:     false,
				Size:      size,
				ModTime:   modTime,
				FirstClus: firstClus,
			}
			if size > 0 {
				needClus := int((size + uint64(r.clusterBytes) - 1) / uint64(r.clusterBytes))
				if needClus < 1 {
					needClus = 1
				}
				chain, closed := r.followChain(firstClus, needClus+64)
				if !closed || uint64(len(chain))*uint64(r.clusterBytes) < size {
					fe.Incomplete = true
				} else {
					fe.Clusters = chain
					var maxSeq uint64
					for _, c := range chain {
						cStart := r.dataStart + int64(c-2)*r.clusterBytes
						if s := r.ov.MaxWriteSeqInRange(cStart, cStart+r.clusterBytes); s > maxSeq {
							maxSeq = s
						}
					}
					fe.MaxWriteSeq = maxSeq
				}
			}
			out[key] = fe
		}
	}
	return nil
}

func extractLfnChars(ent []byte, out *[13]uint16) {
	offsets := [13]int{1, 3, 5, 7, 9, 14, 16, 18, 20, 22, 24, 28, 30}
	for i, off := range offsets {
		out[i] = binary.LittleEndian.Uint16(ent[off : off+2])
	}
}

func assembleLfn(parts []fatLfnPart) string {
	// LFN entries appear on disk in reverse order (N..1); arrange 1..N
	maxSeq := 0
	for _, p := range parts {
		if p.seq > maxSeq {
			maxSeq = p.seq
		}
	}
	if maxSeq == 0 || maxSeq != len(parts) {
		return ""
	}
	ordered := make([][13]uint16, maxSeq)
	seen := make([]bool, maxSeq)
	for _, p := range parts {
		idx := p.seq - 1
		if idx < 0 || idx >= maxSeq || seen[idx] {
			return ""
		}
		seen[idx] = true
		ordered[idx] = p.chars
	}
	var u16 []uint16
	for _, chunk := range ordered {
		for _, c := range chunk {
			if c == 0x0000 || c == 0xFFFF {
				return string(utf16.Decode(u16))
			}
			u16 = append(u16, c)
		}
	}
	return string(utf16.Decode(u16))
}

func decodeShortName(sn [11]byte, ntRes byte) string {
	base := strings.TrimRight(string(sn[0:8]), " ")
	ext := strings.TrimRight(string(sn[8:11]), " ")
	if (ntRes & 0x08) != 0 {
		base = strings.ToLower(base)
	}
	if (ntRes & 0x10) != 0 {
		ext = strings.ToLower(ext)
	}
	if ext != "" {
		return base + "." + ext
	}
	return base
}

func decodeDosDateTime(dosDate, dosTime uint16) time.Time {
	if dosDate == 0 {
		return time.Now()
	}
	year := int((dosDate>>9)&0x7F) + 1980
	month := time.Month((dosDate >> 5) & 0x0F)
	day := int(dosDate & 0x1F)
	if month < 1 || month > 12 {
		month = 1
	}
	if day < 1 || day > 31 {
		day = 1
	}
	hour := int((dosTime >> 11) & 0x1F)
	min := int((dosTime >> 5) & 0x3F)
	sec := int(dosTime&0x1F) * 2
	return time.Date(year, month, day, hour, min, sec, 0, time.UTC)
}
