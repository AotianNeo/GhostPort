package main

import (
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

// ==================== Writable Virtual exFAT 1.00 (Folder Write-Back, >4 GiB!) ====================

// NewWritableVirtualExFATDirBackend maps ANY local directory as a fully WRITABLE Virtual exFAT 1.00 USB drive.
// Supports >4 GiB single files, full Unicode filenames, disk-backed sparse CoW writes, and real-time atomic
// write-back to dirPath on SYNCHRONIZE CACHE, 1.5s write idle, Eject, or Close!
func NewWritableVirtualExFATDirBackend(dirPath string) (*WritableVirtualBackend, error) {
	freeBytes := calcWritableFreeBytes(dirPath, 64*1024*1024*1024)
	return NewWritableVirtualExFATDirBackendWithFree(dirPath, freeBytes)
}

func NewWritableVirtualExFATDirBackendWithFree(dirPath string, extraFreeBytes int64) (*WritableVirtualBackend, error) {
	base, err := NewVirtualExFATDirBackendWithOpts(dirPath, extraFreeBytes)
	if err != nil {
		return nil, err
	}
	initClus := collectInitialExFATFileClus(base.part)
	partStartByte := int64(exfatDefaultStartLBA) * exfatBytesPerSec
	heapStartByte := partStartByte + int64(base.part.clusterHeapOffset)*exfatBytesPerSec

	clusToByte := func(clus uint32) int64 {
		return heapStartByte + int64(clus-2)*base.part.clusterBytes
	}
	parser := func(ov *SparseBlockOverlay) (map[string]*virtFsEntry, error) {
		return parseExFATTree(ov, partStartByte)
	}

	wb, err := NewFolderWritableBackend(
		base,
		base.part.tree,
		base.pool,
		"exFAT-DIR-RW",
		base.part.clusterBytes,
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

func collectInitialExFATFileClus(p *VirtualExFATPartition) map[string]uint32 {
	out := make(map[string]uint32)
	if p == nil || p.tree == nil {
		return out
	}
	idxToClus := make(map[int]uint32, len(p.tree.Files))
	for _, r := range p.runs {
		if r.Kind == exfatRunFile {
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
	walk(p.tree.Root, "")
	return out
}

// ==================== Full exFAT 1.00 Filesystem Parser (NoFatChain + FAT + SetChecksum) ====================

type exfatReader struct {
	ov           *SparseBlockOverlay
	partStart    int64
	bytesPerSec  int64
	clusterBytes int64
	fatStart     int64
	heapStart    int64
	clusterCount uint32
	rootClus     uint32
	fatCache     map[uint32][128]uint32
}

func parseExFATTree(ov *SparseBlockOverlay, partStartByte int64) (map[string]*virtFsEntry, error) {
	var vbr [512]byte
	if _, err := ov.ReadAt(vbr[:], partStartByte); err != nil {
		return nil, fmt.Errorf("read exFAT VBR: %w", err)
	}
	if string(vbr[3:11]) != "EXFAT   " || vbr[510] != 0x55 || vbr[511] != 0xAA {
		return nil, fmt.Errorf("invalid exFAT VBR signature")
	}
	bpsShift := vbr[108]
	spcShift := vbr[109]
	if bpsShift != 9 || spcShift > 20 {
		return nil, fmt.Errorf("unsupported exFAT shift bps=%d spc=%d", bpsShift, spcShift)
	}
	bps := int64(1) << bpsShift
	spc := int64(1) << spcShift
	fatOff := int64(binary.LittleEndian.Uint32(vbr[80:84]))
	heapOff := int64(binary.LittleEndian.Uint32(vbr[88:92]))
	clusCnt := binary.LittleEndian.Uint32(vbr[92:96])
	rootClus := binary.LittleEndian.Uint32(vbr[96:100])
	if clusCnt == 0 || rootClus < 2 || rootClus >= clusCnt+2 {
		return nil, fmt.Errorf("invalid exFAT geometry clusCnt=%d root=%d", clusCnt, rootClus)
	}

	r := &exfatReader{
		ov:           ov,
		partStart:    partStartByte,
		bytesPerSec:  bps,
		clusterBytes: bps * spc,
		fatStart:     partStartByte + fatOff*bps,
		heapStart:    partStartByte + heapOff*bps,
		clusterCount: clusCnt,
		rootClus:     rootClus,
		fatCache:     make(map[uint32][128]uint32, 64),
	}

	out := make(map[string]*virtFsEntry, 128)
	visitedDirs := make(map[uint32]bool)
	// Root directory always uses FAT chain (NoFatChain=false)
	if err := r.walkDir(rootClus, false, 0, "", 0, visitedDirs, out); err != nil {
		return nil, err
	}
	return out, nil
}

func (r *exfatReader) readFatEntry(clus uint32) (uint32, error) {
	secIdx := clus / 128
	entryIdx := clus % 128
	cached, ok := r.fatCache[secIdx]
	if !ok {
		var raw [512]byte
		if _, err := r.ov.ReadAt(raw[:], r.fatStart+int64(secIdx)*512); err != nil {
			return 0, err
		}
		for i := 0; i < 128; i++ {
			cached[i] = binary.LittleEndian.Uint32(raw[i*4 : i*4+4])
		}
		r.fatCache[secIdx] = cached
	}
	return cached[entryIdx], nil
}

// resolveClusters resolves an exFAT cluster run supporting BOTH:
//   - noFatChain == true  (contiguous clusters startClus .. startClus+needClus-1, used by Win/macOS/Linux!)
//   - noFatChain == false (linked FAT chain terminating at >= 0xFFFFFFF8)
func (r *exfatReader) resolveClusters(startClus uint32, noFatChain bool, byteSize uint64, maxLen int) ([]uint32, bool) {
	maxValid := r.clusterCount + 1
	if startClus < 2 || startClus > maxValid {
		return nil, false
	}
	if noFatChain {
		if byteSize == 0 {
			return nil, true
		}
		need := int((byteSize + uint64(r.clusterBytes) - 1) / uint64(r.clusterBytes))
		if need < 1 {
			need = 1
		}
		if need > maxLen || uint64(startClus)+uint64(need)-1 > uint64(maxValid) {
			return nil, false
		}
		chain := make([]uint32, need)
		for i := 0; i < need; i++ {
			chain[i] = startClus + uint32(i)
		}
		return chain, true
	}

	chain := make([]uint32, 0, 8)
	seen := make(map[uint32]bool, 8)
	cur := startClus
	for len(chain) < maxLen {
		if cur < 2 || cur > maxValid || seen[cur] {
			return chain, false
		}
		seen[cur] = true
		chain = append(chain, cur)
		nxt, err := r.readFatEntry(cur)
		if err != nil {
			return chain, false
		}
		if nxt >= 0xFFFFFFF8 {
			return chain, true
		}
		if nxt == 0 || nxt == 1 || nxt == 0xFFFFFFF7 {
			return chain, false
		}
		cur = nxt
	}
	return chain, false
}

func (r *exfatReader) walkDir(startClus uint32, noFatChain bool, dirDataLen uint64, prefix string, depth int, visited map[uint32]bool, out map[string]*virtFsEntry) error {
	if depth > hostMaxDepth || visited[startClus] {
		return nil
	}
	visited[startClus] = true

	chain, ok := r.resolveClusters(startClus, noFatChain, dirDataLen, 65536)
	if !ok || len(chain) == 0 {
		return fmt.Errorf("broken exFAT directory chain at cluster %d (noFatChain=%v)", startClus, noFatChain)
	}

	dirBuf := make([]byte, int64(len(chain))*r.clusterBytes)
	for i, clus := range chain {
		off := r.heapStart + int64(clus-2)*r.clusterBytes
		if _, err := r.ov.ReadAt(dirBuf[int64(i)*r.clusterBytes:int64(i+1)*r.clusterBytes], off); err != nil {
			return err
		}
	}

	totalSlots := len(dirBuf) / 32
	for slot := 0; slot < totalSlots; {
		ent := dirBuf[slot*32 : (slot+1)*32]
		eType := ent[0]
		if eType == 0x00 {
			break // End of directory
		}
		// Bit 7 clear (0x01..0x7F) means deleted/unused entry; 0x81/0x82/0x83 are root system entries
		if eType != 0x85 {
			slot++
			continue
		}

		secCount := int(ent[1])
		if secCount < 2 || slot+1+secCount > totalSlots {
			slot++
			continue
		}
		setBytes := dirBuf[slot*32 : (slot+1+secCount)*32]
		wantCsum := binary.LittleEndian.Uint16(setBytes[2:4])
		if exfatEntrySetChecksum(setBytes) != wantCsum {
			slot++
			continue
		}

		// Secondary entry 0 MUST be Stream Extension (0xC0)
		st := setBytes[32:64]
		if st[0] != 0xC0 {
			slot += 1 + secCount
			continue
		}
		secFlags := st[1]
		childNoFatChain := (secFlags & 0x02) != 0
		nameLen := int(st[3])
		validDataLen := binary.LittleEndian.Uint64(st[8:16])
		firstClus := binary.LittleEndian.Uint32(st[20:24])
		dataLen := binary.LittleEndian.Uint64(st[24:32])
		// Use DataLength (with ValidDataLength guard only if ValidDataLength <= DataLength and non-zero?
		// Per exFAT spec, real file size is DataLength; bytes between ValidDataLength and DataLength are zero.)
		_ = validDataLen

		// Secondary entries 1..secCount-1 are File Name (0xC1)
		u16 := make([]uint16, 0, nameLen)
		validNames := true
		for si := 1; si < secCount; si++ {
			ne := setBytes[(1+si)*32 : (2+si)*32]
			if ne[0] != 0xC1 {
				validNames = false
				break
			}
			for ci := 0; ci < 15 && len(u16) < nameLen; ci++ {
				u16 = append(u16, binary.LittleEndian.Uint16(ne[2+ci*2:4+ci*2]))
			}
		}
		slot += 1 + secCount
		if !validNames || len(u16) == 0 {
			continue
		}

		name := string(utf16.Decode(u16))
		if name == "" || name == "." || name == ".." || strings.ContainsAny(name, `/\`) {
			continue
		}

		attr := binary.LittleEndian.Uint16(setBytes[4:6])
		modRaw := binary.LittleEndian.Uint32(setBytes[12:16])
		modTime := decodeDosDateTime(uint16(modRaw>>16), uint16(modRaw&0xFFFF))

		relPath := name
		if prefix != "" {
			relPath = prefix + "/" + name
		}
		key := strings.ToLower(relPath)

		if (attr & 0x0010) != 0 {
			// Subdirectory
			out[key] = &virtFsEntry{
				RelPath:   filepath.ToSlash(relPath),
				IsDir:     true,
				ModTime:   modTime,
				FirstClus: firstClus,
			}
			if firstClus >= 2 && !isHostSyncIgnoredPath(relPath) {
				if err := r.walkDir(firstClus, childNoFatChain, dataLen, relPath, depth+1, visited, out); err != nil {
					return err
				}
			}
		} else {
			fe := &virtFsEntry{
				RelPath:   filepath.ToSlash(relPath),
				IsDir:     false,
				Size:      dataLen,
				ModTime:   modTime,
				FirstClus: firstClus,
			}
			if dataLen > 0 {
				needClus := int((dataLen + uint64(r.clusterBytes) - 1) / uint64(r.clusterBytes))
				if needClus < 1 {
					needClus = 1
				}
				chain, closed := r.resolveClusters(firstClus, childNoFatChain, dataLen, needClus+64)
				if !closed || uint64(len(chain))*uint64(r.clusterBytes) < dataLen {
					fe.Incomplete = true
				} else {
					fe.Clusters = chain
					var maxSeq uint64
					for _, c := range chain {
						cStart := r.heapStart + int64(c-2)*r.clusterBytes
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
