package main

import (
	"encoding/binary"
	"fmt"
	"strings"
	"unicode/utf16"
)

// ==================== Zero-Copy ISO / UDF Tree Representation ====================

type ISOExtent struct {
	ISOOffset int64  // byte offset inside backing ISO (multiple of 2048)
	Length    uint64 // bytes in this extent
}

type ISONode struct {
	Name       string
	IsDir      bool
	Size       uint64
	Extents    []ISOExtent // non-inline 2048B-aligned ISO extents
	InlineData []byte      // UDF adType==3 embedded small file bytes
	Children   []*ISONode
}

type ISOTree struct {
	Format      string // "UDF" or "Joliet" or "ISO9660"
	VolumeLabel string
	Root        *ISONode
	FileCount   int
	DirCount    int
	MaxFileSize uint64
}

type isoReaderAt interface {
	TotalBytes() int64
	ReadAt(buf []byte, off int64) (int, error)
}

// ParseISOTree parses an optical image with zero data copying.
// It prefers UDF (ECMA-167 / OSTA UDF 1.02+, required for Windows Vista/7/10/11/Server ISOs
// whose ISO9660 bridge only contains a README stub), falling back to Joliet / ISO9660.
func ParseISOTree(src isoReaderAt) (*ISOTree, error) {
	var udfErr error
	if tree, err := parseUDF(src); err == nil && tree.FileCount > 0 {
		return tree, nil
	} else {
		udfErr = err
	}
	tree, isoErr := parseISO9660(src)
	if isoErr == nil && tree.FileCount > 0 {
		return tree, nil
	}
	if udfErr != nil && isoErr != nil {
		return nil, fmt.Errorf("failed to parse ISO as UDF (%v) or ISO9660 (%v)", udfErr, isoErr)
	}
	if isoErr != nil {
		return nil, isoErr
	}
	return nil, fmt.Errorf("ISO contains no readable files")
}

// ==================== OSTA UDF (ECMA-167) Parser ====================

type udfContext struct {
	src        isoReaderAt
	blockSize  uint32
	partStart  map[uint16]uint32 // partitionRef/Num -> starting 2048B sector
	partLength map[uint16]uint32
	visited    map[uint64]bool
	fileCount  int
	dirCount   int
	maxFileSz  uint64
}

func udfTagID(b []byte) uint16 {
	if len(b) < 16 {
		return 0
	}
	// Verify ECMA-167 tag checksum (bytes 0..3 + 5..15 mod 256 == byte 4)
	var sum byte
	for i := 0; i < 16; i++ {
		if i == 4 {
			continue
		}
		sum += b[i]
	}
	if sum != b[4] {
		return 0
	}
	return binary.LittleEndian.Uint16(b[0:2])
}

func decodeOstaCS0(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	compID := raw[0]
	data := raw[1:]
	switch compID {
	case 8:
		runes := make([]rune, 0, len(data))
		for _, c := range data {
			if c == 0 {
				break
			}
			runes = append(runes, rune(c))
		}
		return string(runes)
	case 16:
		u16 := make([]uint16, 0, len(data)/2)
		for i := 0; i+1 < len(data); i += 2 {
			v := binary.BigEndian.Uint16(data[i : i+2])
			if v == 0 {
				break
			}
			u16 = append(u16, v)
		}
		return string(utf16.Decode(u16))
	default:
		return strings.TrimRight(string(raw), "\x00 ")
	}
}

func decodeOstaDstring(field []byte) string {
	if len(field) == 0 {
		return ""
	}
	n := int(field[len(field)-1])
	if n == 0 || n >= len(field) {
		return ""
	}
	return strings.TrimSpace(decodeOstaCS0(field[:n]))
}

func parseUDF(src isoReaderAt) (*ISOTree, error) {
	totalBytes := src.TotalBytes()
	if totalBytes < 257*2048 {
		return nil, fmt.Errorf("image too small for UDF")
	}

	// Verify VRS (BEA01 + NSR02/NSR03) starting at sector 16
	hasNSR := false
	secBuf := make([]byte, 2048)
	for lba := int64(16); lba < 48; lba++ {
		if _, err := src.ReadAt(secBuf, lba*2048); err != nil {
			break
		}
		id := string(secBuf[1:6])
		if id == "NSR02" || id == "NSR03" {
			hasNSR = true
			break
		}
		if id == "TEA01" {
			break
		}
	}
	if !hasNSR {
		return nil, fmt.Errorf("no UDF NSR descriptor found")
	}

	// Locate Anchor Volume Descriptor Pointer (Tag 2) at LBA 256, LastLBA-256, or LastLBA
	totalSectors := totalBytes / 2048
	avdpCandidates := []int64{256}
	if totalSectors > 257 {
		avdpCandidates = append(avdpCandidates, totalSectors-1, totalSectors-257)
	}
	var vdsLen, vdsLoc uint32
	foundAVDP := false
	for _, cand := range avdpCandidates {
		if cand < 0 || cand >= totalSectors {
			continue
		}
		if _, err := src.ReadAt(secBuf, cand*2048); err != nil {
			continue
		}
		if udfTagID(secBuf) == 2 {
			vdsLen = binary.LittleEndian.Uint32(secBuf[16:20])
			vdsLoc = binary.LittleEndian.Uint32(secBuf[20:24])
			if vdsLen >= 2048 {
				foundAVDP = true
				break
			}
		}
	}
	if !foundAVDP {
		return nil, fmt.Errorf("UDF AVDP not found")
	}

	ctx := &udfContext{
		src:        src,
		blockSize:  2048,
		partStart:  make(map[uint16]uint32),
		partLength: make(map[uint16]uint32),
		visited:    make(map[uint64]bool),
	}

	var volLabel string
	var fsdLbn uint32
	var fsdPart uint16
	foundLVD := false

	vdsSectors := int64((vdsLen + 2047) / 2048)
	if vdsSectors > 256 {
		vdsSectors = 256
	}
	for i := int64(0); i < vdsSectors; i++ {
		if _, err := src.ReadAt(secBuf, (int64(vdsLoc)+i)*2048); err != nil {
			break
		}
		tag := udfTagID(secBuf)
		switch tag {
		case 5: // Partition Descriptor
			pNum := binary.LittleEndian.Uint16(secBuf[22:24])
			pStart := binary.LittleEndian.Uint32(secBuf[188:192])
			pLen := binary.LittleEndian.Uint32(secBuf[192:196])
			ctx.partStart[pNum] = pStart
			ctx.partLength[pNum] = pLen
		case 6: // Logical Volume Descriptor
			bs := binary.LittleEndian.Uint32(secBuf[212:216])
			if bs == 2048 || bs == 512 || bs == 4096 {
				ctx.blockSize = bs
			}
			volLabel = decodeOstaDstring(secBuf[84:212])
			// LogicalVolumeContentsUse (16 bytes at offset 248) is long_ad of FileSetDescriptor
			fsdLbn = binary.LittleEndian.Uint32(secBuf[252:256])
			fsdPart = binary.LittleEndian.Uint16(secBuf[256:258])
			foundLVD = true
		case 8: // Terminating Descriptor
			i = vdsSectors
		}
	}
	if !foundLVD || len(ctx.partStart) == 0 {
		return nil, fmt.Errorf("incomplete UDF VDS (lvd=%v parts=%d)", foundLVD, len(ctx.partStart))
	}
	if ctx.blockSize != 2048 {
		return nil, fmt.Errorf("unsupported UDF logical block size %d", ctx.blockSize)
	}

	// Map logical partitionRef -> physical starting sector (for Type 1 partitions, ref 0 -> sole partition)
	fsdOff, err := ctx.partOffset(fsdPart, fsdLbn)
	if err != nil {
		return nil, err
	}
	if _, err := src.ReadAt(secBuf, fsdOff); err != nil {
		return nil, err
	}
	if udfTagID(secBuf) != 256 {
		return nil, fmt.Errorf("expected UDF FileSetDescriptor (256), got %d", udfTagID(secBuf))
	}
	rootLbn := binary.LittleEndian.Uint32(secBuf[404:408])
	rootPart := binary.LittleEndian.Uint16(secBuf[408:410])

	rootNode, err := ctx.readICB(rootPart, rootLbn, "", 0)
	if err != nil {
		return nil, err
	}
	if !rootNode.IsDir {
		return nil, fmt.Errorf("UDF root ICB is not a directory")
	}
	if volLabel == "" {
		volLabel = "GHOSTPORT"
	}
	return &ISOTree{
		Format:      "UDF",
		VolumeLabel: volLabel,
		Root:        rootNode,
		FileCount:   ctx.fileCount,
		DirCount:    ctx.dirCount,
		MaxFileSize: ctx.maxFileSz,
	}, nil
}

func (c *udfContext) partOffset(partRef uint16, lbn uint32) (int64, error) {
	start, ok := c.partStart[partRef]
	if !ok {
		// Fall back to sole partition if partitionMap index != partitionNumber
		if len(c.partStart) == 1 {
			for _, v := range c.partStart {
				start = v
				ok = true
			}
		}
	}
	if !ok {
		return 0, fmt.Errorf("unknown UDF partition %d", partRef)
	}
	return (int64(start) + int64(lbn)) * int64(c.blockSize), nil
}

func (c *udfContext) readICB(partRef uint16, lbn uint32, name string, depth int) (*ISONode, error) {
	if depth > 40 {
		return nil, fmt.Errorf("UDF directory nesting too deep")
	}
	key := (uint64(partRef) << 32) | uint64(lbn)
	if c.visited[key] {
		return nil, fmt.Errorf("UDF cycle at %d:%d", partRef, lbn)
	}

	feOff, err := c.partOffset(partRef, lbn)
	if err != nil {
		return nil, err
	}
	fe := make([]byte, c.blockSize)
	if _, err := c.src.ReadAt(fe, feOff); err != nil {
		return nil, err
	}

	tag := udfTagID(fe)
	var adOffset int
	var lEA, lAD uint32
	switch tag {
	case 261: // File Entry (FE)
		lEA = binary.LittleEndian.Uint32(fe[168:172])
		lAD = binary.LittleEndian.Uint32(fe[172:176])
		adOffset = 176 + int(lEA)
	case 266: // Extended File Entry (EFE)
		lEA = binary.LittleEndian.Uint32(fe[208:212])
		lAD = binary.LittleEndian.Uint32(fe[212:216])
		adOffset = 216 + int(lEA)
	default:
		return nil, fmt.Errorf("unexpected UDF ICB tag %d at %d:%d", tag, partRef, lbn)
	}

	fileType := fe[27] // icbTag.FileType: 4=Directory, 5=File
	icbFlags := binary.LittleEndian.Uint16(fe[34:36])
	adType := icbFlags & 0x07
	infoLen := binary.LittleEndian.Uint64(fe[56:64])

	if adOffset < 0 || adOffset+int(lAD) > len(fe) {
		return nil, fmt.Errorf("invalid UDF AD bounds (%d+%d > %d)", adOffset, lAD, len(fe))
	}
	adBytes := fe[adOffset : adOffset+int(lAD)]

	node := &ISONode{
		Name:  name,
		IsDir: fileType == 4,
		Size:  infoLen,
	}

	if adType == 3 {
		// Embedded inline data inside File Entry
		n := int(infoLen)
		if n > len(adBytes) {
			n = len(adBytes)
		}
		node.InlineData = append([]byte(nil), adBytes[:n]...)
	} else {
		exts, err := c.parseAllocDescs(adType, partRef, adBytes, infoLen, 0)
		if err != nil {
			return nil, err
		}
		node.Extents = exts
	}

	if node.IsDir {
		c.visited[key] = true
		c.dirCount++
		dirData, err := c.readNodeBytes(node)
		if err != nil {
			return nil, err
		}
		pos := 0
		for pos+38 <= len(dirData) {
			if udfTagID(dirData[pos:]) != 257 { // File Identifier Descriptor
				break
			}
			chars := dirData[pos+18]
			lFI := int(dirData[pos+19])
			childLbn := binary.LittleEndian.Uint32(dirData[pos+24 : pos+28])
			childPart := binary.LittleEndian.Uint16(dirData[pos+28 : pos+30])
			lIU := int(binary.LittleEndian.Uint16(dirData[pos+36 : pos+38]))
			recLen := (38 + lIU + lFI + 3) &^ 3
			if recLen < 40 || pos+recLen > len(dirData) {
				break
			}
			// Skip deleted (0x04) and parent ".." (0x08)
			if (chars&0x04) == 0 && (chars&0x08) == 0 && lFI > 0 {
				nameRaw := dirData[pos+38+lIU : pos+38+lIU+lFI]
				childName := decodeOstaCS0(nameRaw)
				if childName != "" && childName != "." && childName != ".." {
					child, err := c.readICB(childPart, childLbn, childName, depth+1)
					if err == nil && (child.IsDir || child.Size > 0 || len(child.Extents) > 0 || len(child.InlineData) == 0) {
						// Include regular files (even 0-byte) and subdirectories; skip symlinks/streams
						if child.IsDir || fileTypeIsRegularOrEmpty(child) {
							node.Children = append(node.Children, child)
						}
					}
				}
			}
			pos += recLen
		}
		// Release directory extents once children are parsed
		node.Extents = nil
		node.InlineData = nil
	} else {
		if fileType != 5 {
			// Ignore symlinks / device nodes / special files
			return &ISONode{Name: name, IsDir: false}, fmt.Errorf("skip non-regular UDF fileType=%d", fileType)
		}
		c.fileCount++
		if node.Size > c.maxFileSz {
			c.maxFileSz = node.Size
		}
	}
	return node, nil
}

func fileTypeIsRegularOrEmpty(_ *ISONode) bool { return true }

func (c *udfContext) parseAllocDescs(adType uint16, defPart uint16, adBytes []byte, remain uint64, depth int) ([]ISOExtent, error) {
	if depth > 16 {
		return nil, fmt.Errorf("UDF allocation extent chain too deep")
	}
	var out []ISOExtent
	step := 8
	if adType == 1 {
		step = 16
	} else if adType != 0 {
		return nil, fmt.Errorf("unsupported UDF adType %d", adType)
	}

	pos := 0
	for pos+step <= len(adBytes) && remain > 0 {
		rawLen := binary.LittleEndian.Uint32(adBytes[pos : pos+4])
		extType := (rawLen >> 30) & 0x03
		extLen := uint64(rawLen & 0x3FFFFFFF)
		if extLen == 0 {
			break
		}
		var lbn uint32
		var pRef uint16 = defPart
		if adType == 0 {
			lbn = binary.LittleEndian.Uint32(adBytes[pos+4 : pos+8])
		} else {
			lbn = binary.LittleEndian.Uint32(adBytes[pos+4 : pos+8])
			pRef = binary.LittleEndian.Uint16(adBytes[pos+8 : pos+10])
		}
		pos += step

		if extType == 3 {
			// Continuation: Allocation Extent Descriptor (Tag 258)
			aedOff, err := c.partOffset(pRef, lbn)
			if err != nil {
				return nil, err
			}
			aedBuf := make([]byte, extLen)
			if _, err := c.src.ReadAt(aedBuf, aedOff); err != nil {
				return nil, err
			}
			if len(aedBuf) >= 24 && udfTagID(aedBuf) == 258 {
				subLen := binary.LittleEndian.Uint32(aedBuf[20:24])
				if int(24+subLen) <= len(aedBuf) {
					subExts, err := c.parseAllocDescs(adType, pRef, aedBuf[24:24+subLen], remain, depth+1)
					if err != nil {
						return nil, err
					}
					for _, se := range subExts {
						out = append(out, se)
						if se.Length >= remain {
							remain = 0
						} else {
							remain -= se.Length
						}
					}
				}
			}
			break
		}

		if extLen > remain {
			extLen = remain
		}
		if extType == 0 {
			isoOff, err := c.partOffset(pRef, lbn)
			if err != nil {
				return nil, err
			}
			// Coalesce contiguous ISO extents
			if n := len(out); n > 0 && out[n-1].ISOOffset+int64(out[n-1].Length) == isoOff && (out[n-1].Length%2048 == 0) {
				out[n-1].Length += extLen
			} else {
				out = append(out, ISOExtent{ISOOffset: isoOff, Length: extLen})
			}
		} else {
			// Unallocated/zeroed extent (sparse): ISOOffset = -1
			out = append(out, ISOExtent{ISOOffset: -1, Length: extLen})
		}
		remain -= extLen
	}
	return out, nil
}

func (c *udfContext) readNodeBytes(n *ISONode) ([]byte, error) {
	if len(n.InlineData) > 0 {
		return n.InlineData, nil
	}
	out := make([]byte, n.Size)
	written := uint64(0)
	for _, ext := range n.Extents {
		if written >= n.Size {
			break
		}
		want := ext.Length
		if written+want > n.Size {
			want = n.Size - written
		}
		if ext.ISOOffset >= 0 {
			if _, err := c.src.ReadAt(out[written:written+want], ext.ISOOffset); err != nil {
				return nil, err
			}
		}
		written += want
	}
	return out, nil
}

// ==================== ISO9660 + Joliet Parser ====================

type iso9660Context struct {
	src       isoReaderAt
	joliet    bool
	fileCount int
	dirCount  int
	maxFileSz uint64
}

func parseISO9660(src isoReaderAt) (*ISOTree, error) {
	if src.TotalBytes() < 17*2048 {
		return nil, fmt.Errorf("image too small for ISO9660")
	}
	sec := make([]byte, 2048)
	var pvd, svd []byte
	for lba := int64(16); lba < 64; lba++ {
		if _, err := src.ReadAt(sec, lba*2048); err != nil {
			break
		}
		if string(sec[1:6]) != "CD001" {
			break
		}
		vdType := sec[0]
		if vdType == 1 && pvd == nil {
			pvd = append([]byte(nil), sec...)
		} else if vdType == 2 && svd == nil {
			// Joliet escape sequences at [88:91]: "%/@", "%/C", "%/E"
			esc := sec[88:91]
			if esc[0] == 0x25 && esc[1] == 0x2F && (esc[2] == 0x40 || esc[2] == 0x43 || esc[2] == 0x45) {
				svd = append([]byte(nil), sec...)
			}
		} else if vdType == 255 {
			break
		}
	}

	chosen := svd
	isJoliet := true
	if chosen == nil {
		chosen = pvd
		isJoliet = false
	}
	if chosen == nil {
		return nil, fmt.Errorf("no ISO9660 volume descriptor found")
	}

	var label string
	if isJoliet {
		label = strings.TrimSpace(decodeUTF16BE(chosen[40:72]))
	} else {
		label = strings.TrimSpace(string(chosen[40:72]))
	}
	if label == "" {
		label = "GHOSTPORT"
	}

	rootLba := binary.LittleEndian.Uint32(chosen[156+2 : 156+6])
	rootSize := binary.LittleEndian.Uint32(chosen[156+10 : 156+14])

	ctx := &iso9660Context{src: src, joliet: isJoliet}
	root := &ISONode{Name: "", IsDir: true}
	if err := ctx.readDir(root, rootLba, rootSize, 0); err != nil {
		return nil, err
	}

	fmtName := "ISO9660"
	if isJoliet {
		fmtName = "Joliet"
	}
	return &ISOTree{
		Format:      fmtName,
		VolumeLabel: label,
		Root:        root,
		FileCount:   ctx.fileCount,
		DirCount:    ctx.dirCount,
		MaxFileSize: ctx.maxFileSz,
	}, nil
}

func (c *iso9660Context) readDir(parent *ISONode, dirLba, dirSize uint32, depth int) error {
	if depth > 40 {
		return fmt.Errorf("ISO9660 directory nesting too deep")
	}
	c.dirCount++
	buf := make([]byte, dirSize)
	if _, err := c.src.ReadAt(buf, int64(dirLba)*2048); err != nil {
		return err
	}

	// Track multi-extent files by name in current directory
	byName := make(map[string]*ISONode)

	pos := 0
	for pos < len(buf) {
		recLen := int(buf[pos])
		if recLen == 0 {
			// Advance to next 2048-byte sector boundary
			nextSec := ((pos / 2048) + 1) * 2048
			if nextSec <= pos {
				break
			}
			pos = nextSec
			continue
		}
		if recLen < 34 || pos+recLen > len(buf) {
			break
		}
		rec := buf[pos : pos+recLen]
		pos += recLen

		extLba := binary.LittleEndian.Uint32(rec[2:6])
		dataLen := binary.LittleEndian.Uint32(rec[10:14])
		flags := rec[25]
		nameLen := int(rec[32])
		if 33+nameLen > len(rec) {
			continue
		}
		rawName := rec[33 : 33+nameLen]
		if nameLen == 1 && (rawName[0] == 0x00 || rawName[0] == 0x01) {
			continue // "." or ".."
		}

		var name string
		if c.joliet {
			name = decodeUTF16BE(rawName)
		} else {
			name = string(rawName)
		}
		// Strip ISO9660 ";1" version suffix and trailing dot
		if semi := strings.IndexByte(name, ';'); semi >= 0 {
			name = name[:semi]
		}
		name = strings.TrimRight(name, ".")
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}

		isDir := (flags & 0x02) != 0
		if isDir {
			sub := &ISONode{Name: name, IsDir: true}
			if err := c.readDir(sub, extLba, dataLen, depth+1); err != nil {
				return err
			}
			parent.Children = append(parent.Children, sub)
			continue
		}

		// File (possibly multi-extent if flags & 0x80)
		isoOff := int64(extLba) * 2048
		if ex, ok := byName[name]; ok {
			ex.Size += uint64(dataLen)
			ex.Extents = append(ex.Extents, ISOExtent{ISOOffset: isoOff, Length: uint64(dataLen)})
			if ex.Size > c.maxFileSz {
				c.maxFileSz = ex.Size
			}
		} else {
			node := &ISONode{
				Name:    name,
				IsDir:   false,
				Size:    uint64(dataLen),
				Extents: []ISOExtent{{ISOOffset: isoOff, Length: uint64(dataLen)}},
			}
			byName[name] = node
			parent.Children = append(parent.Children, node)
			c.fileCount++
			if node.Size > c.maxFileSz {
				c.maxFileSz = node.Size
			}
		}
	}
	return nil
}

func decodeUTF16BE(b []byte) string {
	n := len(b) / 2
	u := make([]uint16, 0, n)
	for i := 0; i+1 < len(b); i += 2 {
		v := binary.BigEndian.Uint16(b[i : i+2])
		if v == 0 {
			break
		}
		u = append(u, v)
	}
	return string(utf16.Decode(u))
}
