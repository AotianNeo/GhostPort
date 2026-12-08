package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSigurgGuardBulkIO(t *testing.T) {
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	defer w.Close()

	payload := []byte("GhostPort SIGURG-safe bulk transfer test payload 0123456789")
	n, err := rawBulkWrite(int(w.Fd()), payload)
	if err != nil || n != len(payload) {
		t.Fatalf("rawBulkWrite failed: n=%d err=%v", n, err)
	}
	got := make([]byte, len(payload))
	m, err := rawBulkRead(int(r.Fd()), got)
	if err != nil || m != len(payload) || !bytes.Equal(got, payload) {
		t.Fatalf("rawBulkRead mismatch: m=%d err=%v got=%q", m, err, got)
	}
}

func TestVirtualFAT32FolderAndFsck(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "EFI", "BOOT")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}
	dataA := bytes.Repeat([]byte("GhostPortFAT32Folder!"), 400)
	dataB := []byte("中文文件名测试 — Hello FAT32 Unicode LFN!")
	if err := os.WriteFile(filepath.Join(dir, "readme.txt"), dataA, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "测试启动.efi"), dataB, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty.bin"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	v, err := NewVirtualFAT32DirBackend(dir)
	if err != nil {
		t.Fatalf("NewVirtualFAT32DirBackend failed: %v", err)
	}
	defer v.Close()

	if v.ModeName() != "FAT32-DIR" {
		t.Fatalf("ModeName = %q, want FAT32-DIR", v.ModeName())
	}

	// Verify MBR + FAT32 partition via real OS fsck_msdos / fsck.fat
	fsckPath, err := exec.LookPath("fsck_msdos")
	if err != nil {
		fsckPath, err = exec.LookPath("fsck.fat")
	}
	if err == nil {
		partImg := filepath.Join(t.TempDir(), "folder.fat32")
		f, err := os.Create(partImg)
		if err != nil {
			t.Fatal(err)
		}
		partBytes := int64(v.partSectors) * 512
		if err := f.Truncate(partBytes); err != nil {
			t.Fatal(err)
		}
		writeLimit := int64(v.dataStartLBA-vfatPartStartLBA)*512 + 512*1024
		if writeLimit > partBytes {
			writeLimit = partBytes
		}
		buf := make([]byte, 256*1024)
		for pos := int64(0); pos < writeLimit; pos += int64(len(buf)) {
			want := int64(len(buf))
			if pos+want > writeLimit {
				want = writeLimit - pos
			}
			if _, err := v.ReadAt(buf[:want], int64(vfatPartStartLBA)*512+pos); err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(buf[:want], pos); err != nil {
				t.Fatal(err)
			}
		}
		_ = f.Close()

		out, err := exec.Command(fsckPath, "-n", partImg).CombinedOutput()
		if err != nil {
			t.Fatalf("%s -n failed on folder FAT32: %v\nOutput:\n%s", filepath.Base(fsckPath), err, string(out))
		}
		t.Logf("%s -n PASSED on Virtual FAT32 folder:\n%s", filepath.Base(fsckPath), string(out))
	}
}

func TestVirtualExFATFolderAndFsckAndOver4GB(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "WindowsISOs", "24H2")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}

	// Regular Unicode file
	smallData := bytes.Repeat([]byte("GhostPort-exFAT-ZeroCopy-"), 500)
	if err := os.WriteFile(filepath.Join(dir, "说明文档_日本語.txt"), smallData, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sub, "empty.txt"), nil, 0644); err != nil {
		t.Fatal(err)
	}

	// Sparse >4 GiB file (5.2 GiB!) with verifiable signature written past the 4 GiB boundary!
	const hugeSize = int64(5)*1024*1024*1024 + 200*1024*1024 // 5.2 GiB
	const sigOff = int64(4)*1024*1024*1024 + 512*1024*1024   // 4.5 GiB
	hugeSig := []byte("GHOSTPORT_OVER_4GB_EXFAT_MARKER_2026_OK!")
	hugePath := filepath.Join(sub, "Win11_24H2_x64.iso")
	hf, err := os.Create(hugePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := hf.Truncate(hugeSize); err != nil {
		_ = hf.Close()
		t.Fatal(err)
	}
	if _, err := hf.WriteAt(hugeSig, sigOff); err != nil {
		_ = hf.Close()
		t.Fatal(err)
	}
	_ = hf.Close()

	b, err := NewVirtualExFATDirBackend(dir)
	if err != nil {
		t.Fatalf("NewVirtualExFATDirBackend failed: %v", err)
	}
	defer b.Close()

	// 1. Verify MBR Partition 1 is type 0x07 at LBA 2048
	var mbr [512]byte
	if _, err := b.ReadAt(mbr[:], 0); err != nil {
		t.Fatal(err)
	}
	if mbr[450] != 0x07 || binary.LittleEndian.Uint32(mbr[454:458]) != exfatDefaultStartLBA || mbr[510] != 0x55 || mbr[511] != 0xAA {
		t.Fatalf("MBR partition 1 invalid: type=0x%02x start=%d", mbr[450], binary.LittleEndian.Uint32(mbr[454:458]))
	}

	// 2. Verify Main & Backup exFAT Boot Regions and Boot Checksum
	var mainBoot, backupBoot [12 * 512]byte
	partStartByte := int64(exfatDefaultStartLBA) * 512
	if _, err := b.ReadAt(mainBoot[:], partStartByte); err != nil {
		t.Fatal(err)
	}
	if _, err := b.ReadAt(backupBoot[:], partStartByte+12*512); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(mainBoot[:], backupBoot[:]) {
		t.Fatalf("exFAT Main and Backup Boot Regions differ")
	}
	if string(mainBoot[3:11]) != "EXFAT   " {
		t.Fatalf("exFAT OEM name = %q", string(mainBoot[3:11]))
	}
	wantCsum := exfatBootChecksum(mainBoot[0 : 11*512])
	gotCsum := binary.LittleEndian.Uint32(mainBoot[11*512 : 11*512+4])
	if gotCsum != wantCsum {
		t.Fatalf("exFAT Boot Checksum mismatch: got 0x%08x want 0x%08x", gotCsum, wantCsum)
	}

	// 3. Verify zero-copy readback of the >4 GiB sparse file past the 4.5 GiB offset!
	foundHuge := false
	for _, r := range b.part.runs {
		if r.Kind == exfatRunFile && b.part.tree.Files[r.FileIdx].Name == "Win11_24H2_x64.iso" {
			foundHuge = true
			if b.part.tree.Files[r.FileIdx].Size != hugeSize {
				t.Fatalf("huge file size = %d, want %d", b.part.tree.Files[r.FileIdx].Size, hugeSize)
			}
			heapOff := int64(b.part.clusterHeapOffset) * 512
			fileStartOff := partStartByte + heapOff + int64(r.StartClus-2)*b.part.clusterBytes
			got := make([]byte, len(hugeSig))
			if _, err := b.ReadAt(got, fileStartOff+sigOff); err != nil {
				t.Fatalf("ReadAt 4.5 GiB failed: %v", err)
			}
			if !bytes.Equal(got, hugeSig) {
				t.Fatalf("4.5 GiB signature mismatch: got %q want %q", got, hugeSig)
			}
		}
	}
	if !foundHuge {
		t.Fatalf("did not find >4 GiB Win11_24H2_x64.iso run in Virtual exFAT")
	}

	// 4. Verify smaller exFAT image with real OS fsck_exfat (macOS) or fsck.exfat (Linux)!
	smallDir := t.TempDir()
	_ = os.MkdirAll(filepath.Join(smallDir, "ISOs"), 0755)
	_ = os.WriteFile(filepath.Join(smallDir, "hello.txt"), smallData, 0644)
	isoPayload := bytes.Repeat([]byte{0x5A, 0xA5}, 65536)
	_ = os.WriteFile(filepath.Join(smallDir, "ISOs", "Ubuntu_24.04_中文.iso"), isoPayload, 0644)
	_ = os.WriteFile(filepath.Join(smallDir, "ISOs", "zero.bin"), nil, 0644)

	sb, err := NewVirtualExFATDirBackend(smallDir)
	if err != nil {
		t.Fatal(err)
	}
	defer sb.Close()

	if fsckMac, err := exec.LookPath("fsck_exfat"); err == nil {
		if hdiutilBin, herr := exec.LookPath("hdiutil"); herr == nil {
			// macOS fsck_exfat requires a block device (DKIOCGETBLOCKCOUNT); attach sparse MBR+exFAT raw image via hdiutil.
			diskImg := filepath.Join(t.TempDir(), "folder.exfat.img")
			f, err := os.Create(diskImg)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(sb.TotalBytes()); err != nil {
				t.Fatal(err)
			}
			// Copy MBR (Sector 0) + partition metadata + all used clusters.
			var sbMbr [512]byte
			if _, err := sb.ReadAt(sbMbr[:], 0); err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(sbMbr[:], 0); err != nil {
				t.Fatal(err)
			}
			partStart := int64(exfatDefaultStartLBA) * 512
			usedEnd := int64(sb.part.clusterHeapOffset)*512 + int64(sb.part.usedClusters)*sb.part.clusterBytes
			if partBytes := int64(sb.part.partSectors) * 512; usedEnd > partBytes {
				usedEnd = partBytes
			}
			buf := make([]byte, 256*1024)
			for pos := int64(0); pos < usedEnd; pos += int64(len(buf)) {
				want := int64(len(buf))
				if pos+want > usedEnd {
					want = usedEnd - pos
				}
				if _, err := sb.part.ReadAt(buf[:want], pos); err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteAt(buf[:want], partStart+pos); err != nil {
					t.Fatal(err)
				}
			}
			_ = f.Close()

			attachOut, err := exec.Command(hdiutilBin, "attach", "-imagekey", "diskimage-class=CRawDiskImage", "-nomount", "-readonly", diskImg).CombinedOutput()
			if err != nil {
				t.Fatalf("hdiutil attach -nomount failed: %v\n%s", err, string(attachOut))
			}
			var baseDev, partDev string
			for _, line := range strings.Split(string(attachOut), "\n") {
				fields := strings.Fields(line)
				if len(fields) == 0 || !strings.HasPrefix(fields[0], "/dev/disk") {
					continue
				}
				if baseDev == "" {
					baseDev = fields[0]
				}
				if strings.HasSuffix(fields[0], "s1") {
					partDev = fields[0]
				}
			}
			if baseDev == "" || partDev == "" {
				t.Fatalf("failed to parse hdiutil devices from:\n%s", string(attachOut))
			}
			defer func() {
				_ = exec.Command(hdiutilBin, "detach", "-force", baseDev).Run()
			}()

			out, err := exec.Command(fsckMac, "-n", partDev).CombinedOutput()
			if err != nil {
				t.Fatalf("fsck_exfat -n %s failed on Virtual exFAT: %v\nOutput:\n%s", partDev, err, string(out))
			}
			t.Logf("fsck_exfat -n %s PASSED on Virtual exFAT:\n%s", partDev, string(out))
		}
	} else if fsckLinux, err := exec.LookPath("fsck.exfat"); err == nil {
		partImg := filepath.Join(t.TempDir(), "folder.exfat")
		f, err := os.Create(partImg)
		if err != nil {
			t.Fatal(err)
		}
		partBytes := int64(sb.part.partSectors) * 512
		if err := f.Truncate(partBytes); err != nil {
			t.Fatal(err)
		}
		usedEnd := int64(sb.part.clusterHeapOffset)*512 + int64(sb.part.usedClusters)*sb.part.clusterBytes
		if usedEnd > partBytes {
			usedEnd = partBytes
		}
		buf := make([]byte, 256*1024)
		for pos := int64(0); pos < usedEnd; pos += int64(len(buf)) {
			want := int64(len(buf))
			if pos+want > usedEnd {
				want = usedEnd - pos
			}
			if _, err := sb.part.ReadAt(buf[:want], pos); err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(buf[:want], pos); err != nil {
				t.Fatal(err)
			}
		}
		_ = f.Close()

		out, err := exec.Command(fsckLinux, "-n", partImg).CombinedOutput()
		if err != nil {
			t.Fatalf("fsck.exfat -n failed on Virtual exFAT: %v\nOutput:\n%s", err, string(out))
		}
		t.Logf("fsck.exfat -n PASSED on Virtual exFAT:\n%s", string(out))
	}
}

func TestVirtualVentoyDualPartitionLayout(t *testing.T) {
	// Prepare synthetic official-shape Ventoy payload dir
	vdir := t.TempDir()
	bootImg := make([]byte, 512)
	bootImg[0] = 0xEB
	bootImg[1] = 0x63
	bootImg[2] = 0x90
	copy(bootImg[10:26], "VENTOY_GRUB_BOOT")
	bootImg[510] = 0x55
	bootImg[511] = 0xAA

	coreImg := bytes.Repeat([]byte("VENTOY_CORE_STAGE2_"), 1024) // ~19 KiB
	efiImg := make([]byte, ventoyPart2Bytes)
	copy(efiImg[0:11], []byte{0xEB, 0x3C, 0x90, 'M', 'S', 'D', 'O', 'S', '5', '.', '0'})
	copy(efiImg[43:54], "VTOYEFI    ")
	efiImg[510] = 0x55
	efiImg[511] = 0xAA
	copy(efiImg[ventoyPart2Bytes-16:], "VTOYEFI_TAIL_OK!")

	if err := os.WriteFile(filepath.Join(vdir, "boot.img"), bootImg, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vdir, "core.img"), coreImg, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vdir, "ventoy.disk.img"), efiImg, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vdir, "version.txt"), []byte("1.1.19\n"), 0644); err != nil {
		t.Fatal(err)
	}

	// Prepare ISO folder with 2 sample ISOs
	isoDir := t.TempDir()
	iso1 := bytes.Repeat([]byte("ISO1_WIN11_DATA_"), 8192)
	iso2 := bytes.Repeat([]byte("ISO2_ARCH_LINUX_"), 4096)
	_ = os.WriteFile(filepath.Join(isoDir, "Win11_24H2.iso"), iso1, 0644)
	_ = os.WriteFile(filepath.Join(isoDir, "ArchLinux.iso"), iso2, 0644)

	vb, err := NewVirtualVentoyBackend(isoDir, vdir)
	if err != nil {
		t.Fatalf("NewVirtualVentoyBackend failed: %v", err)
	}
	defer vb.Close()

	// 1. Validate Sector 0 MBR (boot.img + UUID@384 + sig@440 + Part1 0x80/0x07 + Part2 0x00/0xEF 65536 secs)
	var mbr [512]byte
	if _, err := vb.ReadAt(mbr[:], 0); err != nil {
		t.Fatal(err)
	}
	if string(mbr[10:26]) != "VENTOY_GRUB_BOOT" {
		t.Fatalf("MBR boot.img not copied")
	}
	if !bytes.Equal(mbr[396:400], mbr[440:444]) {
		t.Fatalf("MBR disk signature %x != uuid[12:16] %x", mbr[440:444], mbr[396:400])
	}
	if mbr[446] != 0x80 || mbr[450] != 0x07 || binary.LittleEndian.Uint32(mbr[454:458]) != 2048 {
		t.Fatalf("Ventoy Part 1 invalid: active=0x%02x type=0x%02x start=%d", mbr[446], mbr[450], binary.LittleEndian.Uint32(mbr[454:458]))
	}
	p1Len := binary.LittleEndian.Uint32(mbr[458:462])
	p2Start := binary.LittleEndian.Uint32(mbr[470:474])
	p2Len := binary.LittleEndian.Uint32(mbr[474:478])
	if mbr[462] != 0x00 || mbr[466] != 0xEF || p2Start != 2048+p1Len || p2Start%8 != 0 || p2Len != ventoyPart2Sectors {
		t.Fatalf("Ventoy Part 2 invalid: active=0x%02x type=0x%02x start=%d len=%d (p1Len=%d)", mbr[462], mbr[466], p2Start, p2Len, p1Len)
	}

	// 2. Validate Sector 1..N core.img readback
	gotCore := make([]byte, len(coreImg))
	if _, err := vb.ReadAt(gotCore, 512); err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(gotCore) != sha256.Sum256(coreImg) {
		t.Fatalf("Ventoy core.img readback mismatch")
	}

	// 3. Validate Partition 2 VTOYEFI start & tail readback across boundary
	var efiHead [64]byte
	if _, err := vb.ReadAt(efiHead[:], int64(p2Start)*512); err != nil {
		t.Fatal(err)
	}
	if string(efiHead[43:54]) != "VTOYEFI    " {
		t.Fatalf("VTOYEFI header mismatch: %q", string(efiHead[43:54]))
	}
	var efiTail [16]byte
	if _, err := vb.ReadAt(efiTail[:], vb.TotalBytes()-16); err != nil {
		t.Fatal(err)
	}
	if string(efiTail[:]) != "VTOYEFI_TAIL_OK!" {
		t.Fatalf("VTOYEFI tail mismatch: %q", string(efiTail[:]))
	}
}
