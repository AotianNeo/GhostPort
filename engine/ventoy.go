package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
)

// ==================== Zero-Copy Virtual Ventoy Dual-Partition Synthesizer ====================
//
// Synthesizes a 100% official-spec Ventoy MBR USB disk on-the-fly with ZERO ISO copying:
//   - Sector 0 (MBR):
//       [0..439]   Official Ventoy boot.img (GRUB2 MBR bootstrap)
//       [384..399] 16-byte Ventoy Disk UUID (deterministic per folder)
//       [440..443] 4-byte MBR Disk Signature (= diskUUID[12:16])
//       [446..461] Partition 1: Active(0x80), Type 0x07 (exFAT), Start LBA 2048, 8-sector aligned
//       [462..477] Partition 2: Inactive(0x00), Type 0xEF (EFI System), Start part2StartLBA, 65536 sectors (32 MiB)
//       [510..511] 0x55 0xAA
//   - Sectors 1..2047 (MBR Gap):
//       Official Ventoy core.img (Legacy BIOS GRUB2 stage 1.5/2)
//   - Partition 1 (LBA 2048 .. part2StartLBA-1):
//       GhostPort Zero-Copy Virtual exFAT mapped directly to the user's ISO directory
//       (every ISO is 100% contiguous single-run, >4 GiB supported natively!)
//   - Partition 2 (LBA part2StartLBA .. part2StartLBA+65535):
//       Official Ventoy 32 MiB VTOYEFI FAT16 partition (ventoy.disk.img, lazy pread — zero 32 MiB RAM!)

const (
	ventoyPart1StartLBA = 2048
	ventoyPart2Sectors  = 65536 // Exact 32 MiB (VENTOY_SECTOR_NUM = 65536)
	ventoyPart2Bytes    = ventoyPart2Sectors * 512
	ventoyCoreMaxBytes  = 2047 * 512

	ventoyFallbackVersion = "1.1.19"
	ventoyFallbackURL     = "https://github.com/ventoy/Ventoy/releases/download/v1.1.19/ventoy-1.1.19-linux.tar.gz"
)

type VirtualVentoyBackend struct {
	part1         *VirtualExFATPartition
	pool          *HostFilePool
	efiFile       *os.File // lazy pread handle to 32 MiB ventoy.disk.img
	coreImg       []byte   // <= 1023.5 KiB official Ventoy core.img
	mbrSector     [512]byte
	part2StartLBA uint64
	totalSectors  uint64
	ventoyVersion string
}

// CheckVentoyPayload verifies whether boot.img, core.img, and ventoy.disk.img are installed in ventoyDir.
func CheckVentoyPayload(ventoyDir string) (ready bool, version string, err error) {
	bootInfo, err := os.Stat(filepath.Join(ventoyDir, "boot.img"))
	if err != nil || bootInfo.Size() < 446 {
		return false, "", fmt.Errorf("missing valid boot.img in %s", ventoyDir)
	}
	coreInfo, err := os.Stat(filepath.Join(ventoyDir, "core.img"))
	if err != nil || coreInfo.Size() < 1024 || coreInfo.Size() > ventoyCoreMaxBytes {
		return false, "", fmt.Errorf("missing valid core.img in %s", ventoyDir)
	}
	efiInfo, err := os.Stat(filepath.Join(ventoyDir, "ventoy.disk.img"))
	if err != nil || efiInfo.Size() != ventoyPart2Bytes {
		return false, "", fmt.Errorf("missing valid 32 MiB ventoy.disk.img in %s", ventoyDir)
	}
	verBytes, _ := os.ReadFile(filepath.Join(ventoyDir, "version.txt"))
	ver := strings.TrimSpace(string(verBytes))
	if ver == "" {
		ver = "installed"
	}
	return true, ver, nil
}

// NewVirtualVentoyBackend builds a complete Virtual Ventoy dual-partition USB drive
// exposing all ISOs/IMGs/WIMs inside isoDir as Partition 1 (Zero-Copy exFAT) alongside
// official Ventoy VTOYEFI as Partition 2.
func NewVirtualVentoyBackend(isoDir, ventoyDir string) (*VirtualVentoyBackend, error) {
	return NewVirtualVentoyBackendWithOpts(isoDir, ventoyDir, 0)
}

func NewVirtualVentoyBackendWithOpts(isoDir, ventoyDir string, extraFreeBytes int64) (*VirtualVentoyBackend, error) {
	if ventoyDir == "" {
		ventoyDir = "/data/adb/ghostport/ventoy"
	}
	ready, ver, err := CheckVentoyPayload(ventoyDir)
	if !ready {
		return nil, fmt.Errorf("Ventoy 引导核心未安装（%v），请先下载或导入官方 Ventoy 压缩包", err)
	}

	bootImg, err := os.ReadFile(filepath.Join(ventoyDir, "boot.img"))
	if err != nil || len(bootImg) < 446 {
		return nil, fmt.Errorf("read Ventoy boot.img: %w", err)
	}
	coreImg, err := os.ReadFile(filepath.Join(ventoyDir, "core.img"))
	if err != nil || len(coreImg) == 0 || len(coreImg) > ventoyCoreMaxBytes {
		return nil, fmt.Errorf("read Ventoy core.img: %w", err)
	}
	efiFile, err := os.Open(filepath.Join(ventoyDir, "ventoy.disk.img"))
	if err != nil {
		return nil, fmt.Errorf("open Ventoy ventoy.disk.img: %w", err)
	}

	tree, err := ScanHostDir(isoDir)
	if err != nil {
		_ = efiFile.Close()
		return nil, err
	}
	pool := NewHostFilePool(tree.Files)
	part1, err := NewVirtualExFATPartitionWithOpts(tree, pool, ventoyPart1StartLBA, "Ventoy", extraFreeBytes)
	if err != nil {
		_ = pool.Close()
		_ = efiFile.Close()
		return nil, err
	}

	// Ensure part2StartLBA is strictly 8-sector aligned (4 KiB), matching official ventoy_lib.sh
	part2Start := ventoyPart1StartLBA + part1.partSectors
	if rem := part2Start % 8; rem != 0 {
		part2Start += 8 - rem
	}

	vb := &VirtualVentoyBackend{
		part1:         part1,
		pool:          pool,
		efiFile:       efiFile,
		coreImg:       coreImg,
		part2StartLBA: part2Start,
		totalSectors:  part2Start + ventoyPart2Sectors,
		ventoyVersion: ver,
	}
	vb.buildMBR(bootImg, isoDir)
	return vb, nil
}

// NewWritableVirtualVentoyBackend creates a WRITABLE Virtual Ventoy dual-partition USB drive:
//   - Partition 1 (Zero-Copy Virtual exFAT) is fully read-write with real-time atomic write-back
//     into isoDir (drop new ISOs, edit ventoy/ventoy.json, rename/delete ISOs straight from PC!).
//   - MBR (Sector 0), core.img (Sectors 1..2047), and Partition 2 (32 MiB VTOYEFI) are protected:
//     any transient OS metadata touches stay in the ephemeral CoW overlay and NEVER corrupt
//     the permanent official Ventoy core files on Android!
func NewWritableVirtualVentoyBackend(isoDir, ventoyDir string) (*WritableVirtualBackend, error) {
	freeBytes := calcWritableFreeBytes(isoDir, 64*1024*1024*1024)
	return NewWritableVirtualVentoyBackendWithFree(isoDir, ventoyDir, freeBytes)
}

func NewWritableVirtualVentoyBackendWithFree(isoDir, ventoyDir string, extraFreeBytes int64) (*WritableVirtualBackend, error) {
	base, err := NewVirtualVentoyBackendWithOpts(isoDir, ventoyDir, extraFreeBytes)
	if err != nil {
		return nil, err
	}
	initClus := collectInitialExFATFileClus(base.part1)
	part1StartByte := int64(ventoyPart1StartLBA) * exfatBytesPerSec
	heapStartByte := part1StartByte + int64(base.part1.clusterHeapOffset)*exfatBytesPerSec

	clusToByte := func(clus uint32) int64 {
		return heapStartByte + int64(clus-2)*base.part1.clusterBytes
	}
	parser := func(ov *SparseBlockOverlay) (map[string]*virtFsEntry, error) {
		return parseExFATTree(ov, part1StartByte)
	}

	wb, err := NewFolderWritableBackend(
		base,
		base.part1.tree,
		base.pool,
		"Ventoy("+base.ventoyVersion+")-RW",
		base.part1.clusterBytes,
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

func (v *VirtualVentoyBackend) buildMBR(bootImg []byte, isoDir string) {
	clear(v.mbrSector[:])
	// Official Ventoy VentoyWorker.sh:
	//   dd if=./boot/boot.img bs=1 count=440
	//   disk uuid at offset 384 (16 bytes)
	//   disk signature at offset 440 (4 bytes = uuid[12:16])
	copy(v.mbrSector[0:440], bootImg[0:440])

	uuidHash := sha256.Sum256([]byte("ghostport-ventoy-disk-uuid:" + isoDir))
	// Set RFC4122 v4 variant bits so it looks like a clean random UUID
	uuidHash[6] = (uuidHash[6] & 0x0F) | 0x40
	uuidHash[8] = (uuidHash[8] & 0x3F) | 0x80
	copy(v.mbrSector[384:400], uuidHash[0:16])
	copy(v.mbrSector[440:444], uuidHash[12:16])
	v.mbrSector[444] = 0x00
	v.mbrSector[445] = 0x00

	// Partition 1 (offset 446): Active (0x80), Type 0x07 (exFAT), LBA 2048 .. part2StartLBA-1
	p1 := v.mbrSector[446:462]
	p1[0] = 0x80
	p1[1] = 0x20
	p1[2] = 0x21
	p1[3] = 0x00
	p1[4] = 0x07
	p1[5] = 0xFE
	p1[6] = 0xFF
	p1[7] = 0xFF
	binary.LittleEndian.PutUint32(p1[8:12], ventoyPart1StartLBA)
	p1Secs := v.part2StartLBA - ventoyPart1StartLBA
	if p1Secs > 0xFFFFFFFF {
		p1Secs = 0xFFFFFFFF
	}
	binary.LittleEndian.PutUint32(p1[12:16], uint32(p1Secs))

	// Partition 2 (offset 462): Inactive (0x00), Type 0xEF (EFI System Partition), Exact 32 MiB (65536 sectors)
	p2 := v.mbrSector[462:478]
	p2[0] = 0x00
	p2[1] = 0xFE
	p2[2] = 0xFF
	p2[3] = 0xFF
	p2[4] = 0xEF
	p2[5] = 0xFE
	p2[6] = 0xFF
	p2[7] = 0xFF
	binary.LittleEndian.PutUint32(p2[8:12], uint32(v.part2StartLBA))
	binary.LittleEndian.PutUint32(p2[12:16], ventoyPart2Sectors)

	v.mbrSector[510] = 0x55
	v.mbrSector[511] = 0xAA
}

func (v *VirtualVentoyBackend) BlockSize() uint32 { return 512 }
func (v *VirtualVentoyBackend) NumBlocks() uint64 { return v.totalSectors }
func (v *VirtualVentoyBackend) TotalBytes() int64 { return int64(v.totalSectors) * 512 }
func (v *VirtualVentoyBackend) ReadOnly() bool    { return true }
func (v *VirtualVentoyBackend) IsOptical() bool   { return false }
func (v *VirtualVentoyBackend) ModeName() string  { return "Ventoy(" + v.ventoyVersion + ")" }
func (v *VirtualVentoyBackend) Sync() error       { return nil }
func (v *VirtualVentoyBackend) Close() error {
	_ = v.pool.Close()
	if v.efiFile != nil {
		return v.efiFile.Close()
	}
	return nil
}

func (v *VirtualVentoyBackend) WriteAt(_ []byte, _ int64) (int, error) {
	return 0, syscall.EROFS
}

func (v *VirtualVentoyBackend) ReadAt(buf []byte, off int64) (int, error) {
	if len(buf) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, fmt.Errorf("negative Ventoy read offset %d", off)
	}
	totalBytes := v.TotalBytes()
	if off >= totalBytes {
		clear(buf)
		return len(buf), nil
	}

	p1Start := int64(ventoyPart1StartLBA) * 512
	p2Start := int64(v.part2StartLBA) * 512

	done := 0
	for done < len(buf) {
		cur := off + int64(done)
		if cur >= totalBytes {
			clear(buf[done:])
			return len(buf), nil
		}
		rem := len(buf) - done

		switch {
		case cur < 512:
			// Zone 0: MBR Sector 0
			take := 512 - int(cur)
			if take > rem {
				take = rem
			}
			copy(buf[done:done+take], v.mbrSector[cur:cur+int64(take)])
			done += take

		case cur < p1Start:
			// Zone 1: MBR Gap Sectors 1..2047 (official Ventoy core.img + zero padding)
			take := int(p1Start - cur)
			if take > rem {
				take = rem
			}
			coreOff := cur - 512
			coreLen := int64(len(v.coreImg))
			if coreOff >= coreLen {
				clear(buf[done : done+take])
			} else {
				copyEnd := coreOff + int64(take)
				if copyEnd > coreLen {
					n := int(coreLen - coreOff)
					copy(buf[done:done+n], v.coreImg[coreOff:coreLen])
					clear(buf[done+n : done+take])
				} else {
					copy(buf[done:done+take], v.coreImg[coreOff:copyEnd])
				}
			}
			done += take

		case cur < p2Start:
			// Zone 2: Partition 1 (Zero-Copy Virtual exFAT mapped to user ISO folder!)
			take := rem
			if int64(take) > p2Start-cur {
				take = int(p2Start - cur)
			}
			if _, err := v.part1.ReadAt(buf[done:done+take], cur-p1Start); err != nil {
				return done, err
			}
			done += take

		default:
			// Zone 3: Partition 2 (Official 32 MiB VTOYEFI FAT16 image via lazy pread)
			take := rem
			if int64(take) > totalBytes-cur {
				take = int(totalBytes - cur)
			}
			n, err := v.efiFile.ReadAt(buf[done:done+take], cur-p2Start)
			if err != nil && err != io.EOF {
				return done + n, err
			}
			if n < take {
				clear(buf[done+n : done+take])
			}
			done += take
		}
	}
	return len(buf), nil
}

// ==================== Official Ventoy Payload Installer (Online + Offline) ====================

func findXzDecompressor() (string, []string, error) {
	// Prefer KernelSU / Magisk / APatch busybox or standard xzcat/xz on Android & Linux/macOS
	busyboxCands := []string{
		"/data/adb/ksu/bin/busybox",
		"/data/adb/magisk/busybox",
		"/data/adb/ap/bin/busybox",
	}
	for _, bb := range busyboxCands {
		if st, err := os.Stat(bb); err == nil && !st.IsDir() {
			return bb, []string{"xzcat"}, nil
		}
	}
	xzCands := []string{
		"/data/data/com.termux/files/usr/bin/xzcat",
		"/usr/bin/xzcat",
		"/usr/local/bin/xzcat",
		"/opt/homebrew/bin/xzcat",
	}
	for _, p := range xzCands {
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p, nil, nil
		}
	}
	if p, err := exec.LookPath("xzcat"); err == nil {
		return p, nil, nil
	}
	if p, err := exec.LookPath("xz"); err == nil {
		return p, []string{"-dc"}, nil
	}
	if p, err := exec.LookPath("busybox"); err == nil {
		return p, []string{"xzcat"}, nil
	}
	return "", nil, fmt.Errorf("未找到 xzcat/busybox 解压工具，无法解压 Ventoy .xz 镜像")
}

func decompressXZ(xzData []byte) ([]byte, error) {
	bin, args, err := findXzDecompressor()
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(bin, args...)
	cmd.Stdin = bytes.NewReader(xzData)
	var out, errBuf bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errBuf
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s %v failed: %v (%s)", bin, args, err, strings.TrimSpace(errBuf.String()))
	}
	return out.Bytes(), nil
}

func downloadArchiveViaCurl(url, destPath string) error {
	curlBin := ""
	for _, cand := range []string{"/data/data/com.termux/files/usr/bin/curl", "/system/bin/curl", "/usr/bin/curl"} {
		if st, err := os.Stat(cand); err == nil && !st.IsDir() {
			curlBin = cand
			break
		}
	}
	if curlBin == "" {
		if p, err := exec.LookPath("curl"); err == nil {
			curlBin = p
		}
	}
	if curlBin == "" {
		return fmt.Errorf("请通过 GhostPort 应用或 `ghostport ventoy install auto` 下载官方 Ventoy（独立 CLI 模式未找到 curl）")
	}
	cmd := exec.Command(curlBin, "-fsSL", "--connect-timeout", "15", "--max-time", "180", "-o", destPath, url)
	out, err := cmd.CombinedOutput()
	if err != nil {
		_ = os.Remove(destPath)
		return fmt.Errorf("下载官方 Ventoy 失败 (%s): %v (%s)", url, err, strings.TrimSpace(string(out)))
	}
	return nil
}

func extractVentoyVersionFromName(name string) string {
	re := regexp.MustCompile(`ventoy-([0-9]+\.[0-9]+\.[0-9]+)`)
	if m := re.FindStringSubmatch(strings.ToLower(name)); len(m) == 2 {
		return m[1]
	}
	return ""
}

// InstallVentoyPayload extracts official Ventoy boot.img, core.img, and 32 MiB ventoy.disk.img
// into destDir from either a local .tar.gz / .zip archive (or "auto"/URL via curl in standalone CLI).
func InstallVentoyPayload(source, destDir string) (string, error) {
	if destDir == "" {
		destDir = "/data/adb/ghostport/ventoy"
	}
	if err := os.MkdirAll(destDir, 0755); err != nil {
		return "", fmt.Errorf("mkdir %s: %w", destDir, err)
	}

	var archivePath string
	var cleanupTmp bool
	var detectedVer string

	srcTrim := strings.TrimSpace(source)
	if srcTrim == "" || strings.EqualFold(srcTrim, "auto") || strings.HasPrefix(srcTrim, "http://") || strings.HasPrefix(srcTrim, "https://") {
		url := ventoyFallbackURL
		detectedVer = ventoyFallbackVersion
		if strings.HasPrefix(srcTrim, "http://") || strings.HasPrefix(srcTrim, "https://") {
			url = srcTrim
			detectedVer = extractVentoyVersionFromName(url)
		}
		tmpFile := filepath.Join(destDir, ".ventoy_dl.tmp")
		if err := downloadArchiveViaCurl(url, tmpFile); err != nil {
			return "", err
		}
		archivePath = tmpFile
		cleanupTmp = true
	} else {
		archivePath = srcTrim
		detectedVer = extractVentoyVersionFromName(filepath.Base(archivePath))
	}
	if cleanupTmp {
		defer os.Remove(archivePath)
	}

	var bootRaw, coreXZ, coreRaw, efiXZ, efiRaw []byte
	var verFileContent string

	lowerArc := strings.ToLower(archivePath)
	isZip := strings.HasSuffix(lowerArc, ".zip")
	if !isZip {
		// Detect ZIP magic header even on .tmp downloads
		if f, err := os.Open(archivePath); err == nil {
			var magic [4]byte
			_, _ = io.ReadFull(f, magic[:])
			_ = f.Close()
			if magic[0] == 'P' && magic[1] == 'K' {
				isZip = true
			}
		}
	}

	collectEntry := func(entryPath string, r io.Reader) error {
		norm := strings.ReplaceAll(entryPath, "\\", "/")
		switch {
		case strings.HasSuffix(norm, "/boot/boot.img") || norm == "boot/boot.img":
			b, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			bootRaw = b
		case strings.HasSuffix(norm, "/boot/core.img.xz") || norm == "boot/core.img.xz":
			b, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			coreXZ = b
		case strings.HasSuffix(norm, "/boot/core.img") || norm == "boot/core.img":
			b, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			coreRaw = b
		case strings.HasSuffix(norm, "/ventoy/ventoy.disk.img.xz") || norm == "ventoy/ventoy.disk.img.xz":
			b, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			efiXZ = b
		case strings.HasSuffix(norm, "/ventoy/ventoy.disk.img") || norm == "ventoy/ventoy.disk.img":
			b, err := io.ReadAll(r)
			if err != nil {
				return err
			}
			efiRaw = b
		case strings.HasSuffix(norm, "/ventoy/version") || norm == "ventoy/version":
			b, err := io.ReadAll(r)
			if err == nil {
				verFileContent = strings.TrimSpace(string(b))
			}
		}
		return nil
	}

	if isZip {
		zr, err := zip.OpenReader(archivePath)
		if err != nil {
			return "", fmt.Errorf("打开 Ventoy ZIP 失败: %w", err)
		}
		defer zr.Close()
		for _, f := range zr.File {
			if f.FileInfo().IsDir() {
				continue
			}
			rc, err := f.Open()
			if err != nil {
				return "", err
			}
			err = collectEntry(f.Name, rc)
			_ = rc.Close()
			if err != nil {
				return "", err
			}
		}
	} else {
		f, err := os.Open(archivePath)
		if err != nil {
			return "", fmt.Errorf("打开 Ventoy 压缩包失败: %w", err)
		}
		defer f.Close()
		gz, err := gzip.NewReader(f)
		if err != nil {
			return "", fmt.Errorf("解压 Ventoy .tar.gz 失败: %w", err)
		}
		defer gz.Close()
		tr := tar.NewReader(gz)
		for {
			hdr, err := tr.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return "", fmt.Errorf("读取 Ventoy tar 条目失败: %w", err)
			}
			if hdr.Typeflag != tar.TypeReg {
				continue
			}
			if err := collectEntry(hdr.Name, tr); err != nil {
				return "", err
			}
		}
	}

	if len(bootRaw) < 446 {
		return "", fmt.Errorf("压缩包中缺少 boot/boot.img，请确认是官方 Ventoy 发布包")
	}
	if len(coreRaw) == 0 {
		if len(coreXZ) == 0 {
			return "", fmt.Errorf("压缩包中缺少 boot/core.img.xz")
		}
		var err error
		coreRaw, err = decompressXZ(coreXZ)
		if err != nil {
			return "", fmt.Errorf("解压 core.img.xz 失败: %w", err)
		}
	}
	if len(efiRaw) == 0 {
		if len(efiXZ) == 0 {
			return "", fmt.Errorf("压缩包中缺少 ventoy/ventoy.disk.img.xz")
		}
		var err error
		efiRaw, err = decompressXZ(efiXZ)
		if err != nil {
			return "", fmt.Errorf("解压 ventoy.disk.img.xz 失败: %w", err)
		}
	}

	if len(coreRaw) == 0 || len(coreRaw) > ventoyCoreMaxBytes {
		return "", fmt.Errorf("core.img 大小异常 (%d bytes)", len(coreRaw))
	}
	if len(efiRaw) != ventoyPart2Bytes {
		return "", fmt.Errorf("ventoy.disk.img 大小异常 (%d bytes，期望 33554432)", len(efiRaw))
	}

	ver := verFileContent
	if ver == "" {
		ver = detectedVer
	}
	if ver == "" {
		ver = "1.1.x"
	}

	writeAtomic := func(name string, data []byte) error {
		tmp := filepath.Join(destDir, "."+name+".tmp")
		dst := filepath.Join(destDir, name)
		if err := os.WriteFile(tmp, data, 0644); err != nil {
			return err
		}
		return os.Rename(tmp, dst)
	}
	if err := writeAtomic("boot.img", bootRaw); err != nil {
		return "", err
	}
	if err := writeAtomic("core.img", coreRaw); err != nil {
		return "", err
	}
	if err := writeAtomic("ventoy.disk.img", efiRaw); err != nil {
		return "", err
	}
	if err := writeAtomic("version.txt", []byte(ver+"\n")); err != nil {
		return "", err
	}
	return ver, nil
}
