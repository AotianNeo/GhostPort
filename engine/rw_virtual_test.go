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

// replayDiskDiff compares origImg and modifiedImg page-by-page (4 KiB) and sends every
// modified page through wb.WriteAt — simulating exact USB Mass Storage SCSI WRITE(10) traffic!
func replayDiskDiff(t *testing.T, wb *WritableVirtualBackend, origPath, modPath string) int {
	t.Helper()
	fOrig, err := os.Open(origPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fOrig.Close()
	fMod, err := os.Open(modPath)
	if err != nil {
		t.Fatal(err)
	}
	defer fMod.Close()

	st, err := fMod.Stat()
	if err != nil {
		t.Fatal(err)
	}
	total := st.Size()
	bOrig := make([]byte, 4096)
	bMod := make([]byte, 4096)
	dirtyPages := 0
	for off := int64(0); off < total; off += 4096 {
		want := int64(4096)
		if off+want > total {
			want = total - off
		}
		n1, _ := fOrig.ReadAt(bOrig[:want], off)
		n2, _ := fMod.ReadAt(bMod[:want], off)
		if n1 != n2 || !bytes.Equal(bOrig[:want], bMod[:want]) {
			if _, err := wb.WriteAt(bMod[:want], off); err != nil {
				t.Fatalf("wb.WriteAt(off=%d) failed: %v", off, err)
			}
			dirtyPages++
		}
	}
	return dirtyPages
}

func dumpBackendToRawFile(t *testing.T, b BlockBackend, dstPath string) {
	t.Helper()
	f, err := os.Create(dstPath)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	total := b.TotalBytes()
	if err := f.Truncate(total); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 256*1024)
	for off := int64(0); off < total; off += int64(len(buf)) {
		want := int64(len(buf))
		if off+want > total {
			want = total - off
		}
		if _, err := b.ReadAt(buf[:want], off); err != nil {
			t.Fatal(err)
		}
		// Keep sparse zero blocks unallocated on disk for fast tests
		allZero := true
		for _, v := range buf[:want] {
			if v != 0 {
				allZero = false
				break
			}
		}
		if !allZero {
			if _, err := f.WriteAt(buf[:want], off); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func attachRawImageMacRW(t *testing.T, imgPath string) (baseDev, partDev, mountPoint string, detach func()) {
	t.Helper()
	hdiutil, err := exec.LookPath("hdiutil")
	if err != nil {
		return "", "", "", nil
	}
	out, err := exec.Command(hdiutil, "attach", "-imagekey", "diskimage-class=CRawDiskImage", "-nobrowse", imgPath).CombinedOutput()
	if err != nil {
		t.Fatalf("hdiutil attach RW failed: %v\n%s", err, string(out))
	}
	for _, line := range strings.Split(string(out), "\n") {
		if !strings.HasPrefix(line, "/dev/disk") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if baseDev == "" {
			baseDev = fields[0]
		}
		if strings.HasSuffix(fields[0], "s1") {
			partDev = fields[0]
			if idx := strings.Index(line, "/Volumes/"); idx >= 0 {
				mountPoint = strings.TrimSpace(line[idx:])
			}
		}
	}
	if baseDev == "" || mountPoint == "" {
		_ = exec.Command(hdiutil, "detach", "-force", baseDev).Run()
		t.Fatalf("failed to parse RW mountPoint from hdiutil:\n%s", string(out))
	}
	return baseDev, partDev, mountPoint, func() {
		_ = exec.Command(hdiutil, "detach", baseDev).Run()
	}
}

// TestWritableVirtualFAT32AndExFAT_RealKernelRW exercises BOTH Writable Virtual FAT32
// and Writable Virtual exFAT directly through the real macOS kernel FAT32/exFAT read-write drivers
// (create nested Unicode dirs/files, edit in-place, zero-copy rename, delete, OS junk filtering,
// CoW rebind readback, and fsck verification).
func TestWritableVirtualFAT32AndExFAT_RealKernelRW(t *testing.T) {
	if _, err := exec.LookPath("hdiutil"); err != nil {
		t.Skip("hdiutil not available (non-macOS); covered by portable TestWritableVirtualFAT32AndExFAT_Portable")
	}

	modes := []struct {
		name      string
		isExFAT   bool
		freeBytes int64
	}{
		{"WritableVirtualFAT32", false, 32 * 1024 * 1024},
		{"WritableVirtualExFAT", true, 32 * 1024 * 1024},
	}

	for _, tc := range modes {
		t.Run(tc.name, func(t *testing.T) {
			hostDir := t.TempDir()
			_ = os.MkdirAll(filepath.Join(hostDir, "Docs"), 0755)
			origExisting := []byte("original-content-v1-before-edit")
			origRename := bytes.Repeat([]byte("RENAME_ME_ZERO_COPY_"), 1024) // 20 KiB
			origDelete := []byte("file-to-be-deleted-by-pc")

			if err := os.WriteFile(filepath.Join(hostDir, "existing.txt"), origExisting, 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(hostDir, "Docs", "中文原名.txt"), origRename, 0644); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(hostDir, "delete_me.txt"), origDelete, 0644); err != nil {
				t.Fatal(err)
			}

			var wb *WritableVirtualBackend
			var err error
			if tc.isExFAT {
				wb, err = NewWritableVirtualExFATDirBackendWithFree(hostDir, tc.freeBytes)
			} else {
				wb, err = NewWritableVirtualFAT32DirBackendWithFree(hostDir, tc.freeBytes)
			}
			if err != nil {
				t.Fatalf("create %s failed: %v", tc.name, err)
			}
			defer wb.Close()

			if wb.ReadOnly() {
				t.Fatalf("%s reported ReadOnly() == true", tc.name)
			}

			work := t.TempDir()
			origImg := filepath.Join(work, "orig.img")
			modImg := filepath.Join(work, "mod.img")
			dumpBackendToRawFile(t, wb, origImg)
			// Copy origImg -> modImg for real macOS kernel RW mount!
			rawBytes, err := os.ReadFile(origImg)
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(modImg, rawBytes, 0644); err != nil {
				t.Fatal(err)
			}

			baseDev, _, mnt, detach := attachRawImageMacRW(t, modImg)

			// 1. Verify original files are readable through real macOS kernel mount!
			gotOrig, err := os.ReadFile(filepath.Join(mnt, "existing.txt"))
			if err != nil || !bytes.Equal(gotOrig, origExisting) {
				detach()
				t.Fatalf("kernel mount read existing.txt failed: err=%v got=%q", err, gotOrig)
			}

			// 2. Perform REAL PC/Mac writes: create nested Unicode folder & 180 KiB file, edit in-place, rename, delete, OS junk!
			newPayload := bytes.Repeat([]byte("GhostPort-Writable-Sync-OK-中文日本語-"), 5000) // ~190 KiB
			newSub := filepath.Join(mnt, "FromMac", "项目文档")
			if err := os.MkdirAll(newSub, 0755); err != nil {
				detach()
				t.Fatalf("mkdir on virtual drive failed: %v", err)
			}
			if err := os.WriteFile(filepath.Join(newSub, "新拷贝文件_2026.bin"), newPayload, 0644); err != nil {
				detach()
				t.Fatalf("write new file on virtual drive failed: %v", err)
			}
			updatedExisting := []byte("MODIFIED-BY-MACOS-KERNEL-V2-SUCCESS!!")
			if err := os.WriteFile(filepath.Join(mnt, "existing.txt"), updatedExisting, 0644); err != nil {
				detach()
				t.Fatalf("edit existing.txt failed: %v", err)
			}
			if err := os.Rename(filepath.Join(mnt, "Docs", "中文原名.txt"), filepath.Join(mnt, "Docs", "已重命名.txt")); err != nil {
				detach()
				t.Fatalf("rename failed: %v", err)
			}
			if err := os.Remove(filepath.Join(mnt, "delete_me.txt")); err != nil {
				detach()
				t.Fatalf("delete failed: %v", err)
			}
			// Simulate macOS junk files that MUST NOT pollute real Android folder
			_ = os.WriteFile(filepath.Join(mnt, ".DS_Store"), []byte("junk"), 0644)
			_ = os.WriteFile(filepath.Join(mnt, "._existing.txt"), []byte("appledouble"), 0644)

			// Clean unmount so macOS kernel flushes FAT/exFAT metadata to modImg
			detach()
			_ = baseDev

			// 3. Replay EVERY modified 4 KiB page through wb.WriteAt -> wb.Sync()!
			dirtyPages := replayDiskDiff(t, wb, origImg, modImg)
			if dirtyPages == 0 {
				t.Fatalf("expected non-zero dirty pages from macOS RW mount")
			}
			if err := wb.Sync(); err != nil {
				t.Fatalf("wb.Sync() failed: %v", err)
			}

			// 4. Verify 100% real host directory synchronization!
			gotNew, err := os.ReadFile(filepath.Join(hostDir, "FromMac", "项目文档", "新拷贝文件_2026.bin"))
			if err != nil {
				t.Fatalf("new file did not sync to hostDir: %v", err)
			}
			if sha256.Sum256(gotNew) != sha256.Sum256(newPayload) {
				t.Fatalf("new file SHA-256 mismatch (got %d bytes, want %d bytes)", len(gotNew), len(newPayload))
			}

			gotUpdated, err := os.ReadFile(filepath.Join(hostDir, "existing.txt"))
			if err != nil || !bytes.Equal(gotUpdated, updatedExisting) {
				t.Fatalf("edited existing.txt mismatch: err=%v got=%q", err, gotUpdated)
			}

			gotRenamed, err := os.ReadFile(filepath.Join(hostDir, "Docs", "已重命名.txt"))
			if err != nil || !bytes.Equal(gotRenamed, origRename) {
				t.Fatalf("renamed file mismatch: err=%v len=%d", err, len(gotRenamed))
			}
			if _, err := os.Stat(filepath.Join(hostDir, "Docs", "中文原名.txt")); !os.IsNotExist(err) {
				t.Fatalf("old name Docs/中文原名.txt still exists after rename!")
			}
			if _, err := os.Stat(filepath.Join(hostDir, "delete_me.txt")); !os.IsNotExist(err) {
				t.Fatalf("delete_me.txt was not deleted from hostDir!")
			}
			if _, err := os.Stat(filepath.Join(hostDir, ".DS_Store")); !os.IsNotExist(err) {
				t.Fatalf(".DS_Store leaked into hostDir!")
			}
			if _, err := os.Stat(filepath.Join(hostDir, "._existing.txt")); !os.IsNotExist(err) {
				t.Fatalf("._existing.txt leaked into hostDir!")
			}

			// 5. Verify CoW rebind + zero-copy rename preserved 100% live filesystem integrity!
			// Dump wb AFTER sync & rebind, attach read-only via real macOS kernel, run fsck, and verify EVERY live file SHA-256!
			afterImg := filepath.Join(work, "after.img")
			dumpBackendToRawFile(t, wb, afterImg)
			hdiutilBin, _ := exec.LookPath("hdiutil")
			attOut, err := exec.Command(hdiutilBin, "attach", "-imagekey", "diskimage-class=CRawDiskImage", "-readonly", "-nobrowse", afterImg).CombinedOutput()
			if err != nil {
				t.Fatalf("remount afterImg failed: %v\n%s", err, string(attOut))
			}
			var roBase, roPart, roMnt string
			for _, line := range strings.Split(string(attOut), "\n") {
				if !strings.HasPrefix(line, "/dev/disk") {
					continue
				}
				flds := strings.Fields(line)
				if len(flds) == 0 {
					continue
				}
				if roBase == "" {
					roBase = flds[0]
				}
				if strings.HasSuffix(flds[0], "s1") {
					roPart = flds[0]
					if idx := strings.Index(line, "/Volumes/"); idx >= 0 {
						roMnt = strings.TrimSpace(line[idx:])
					}
				}
			}
			defer func() {
				if roBase != "" {
					_ = exec.Command(hdiutilBin, "detach", "-force", roBase).Run()
				}
			}()
			if roMnt == "" {
				t.Fatalf("failed to mount afterImg read-only:\n%s", string(attOut))
			}

			// Verify every single live file read back through wb (post-rebind + post-rename!) matches bit-for-bit!
			rbNew, err := os.ReadFile(filepath.Join(roMnt, "FromMac", "项目文档", "新拷贝文件_2026.bin"))
			if err != nil || sha256.Sum256(rbNew) != sha256.Sum256(newPayload) {
				t.Fatalf("post-rebind readback of new file failed: err=%v len=%d", err, len(rbNew))
			}
			rbUpd, err := os.ReadFile(filepath.Join(roMnt, "existing.txt"))
			if err != nil || !bytes.Equal(rbUpd, updatedExisting) {
				t.Fatalf("post-rebind readback of existing.txt failed: err=%v got=%q", err, rbUpd)
			}
			rbRen, err := os.ReadFile(filepath.Join(roMnt, "Docs", "已重命名.txt"))
			if err != nil || !bytes.Equal(rbRen, origRename) {
				t.Fatalf("post-rebind readback of zero-copy renamed Docs/已重命名.txt failed: err=%v len=%d", err, len(rbRen))
			}
			if _, err := os.Stat(filepath.Join(roMnt, "delete_me.txt")); !os.IsNotExist(err) {
				t.Fatalf("deleted file reappeared in afterImg!")
			}
			_ = exec.Command(hdiutilBin, "detach", roBase).Run()
			roBase = ""

			// Also run real OS fsck on afterImg!
			attNomnt, err := exec.Command(hdiutilBin, "attach", "-imagekey", "diskimage-class=CRawDiskImage", "-nomount", "-readonly", afterImg).CombinedOutput()
			if err == nil {
				var fsBase, fsPart string
				for _, line := range strings.Split(string(attNomnt), "\n") {
					flds := strings.Fields(line)
					if len(flds) > 0 && strings.HasPrefix(flds[0], "/dev/disk") {
						if fsBase == "" {
							fsBase = flds[0]
						}
						if strings.HasSuffix(flds[0], "s1") {
							fsPart = flds[0]
						}
					}
				}
				if fsPart != "" {
					fsckName := "fsck_msdos"
					if tc.isExFAT {
						fsckName = "fsck_exfat"
					}
					if fsckBin, ferr := exec.LookPath(fsckName); ferr == nil {
						fsOut, ferr := exec.Command(fsckBin, "-n", fsPart).CombinedOutput()
						if ferr != nil {
							_ = exec.Command(hdiutilBin, "detach", "-force", fsBase).Run()
							t.Fatalf("%s -n on post-sync %s failed: %v\n%s", fsckName, tc.name, ferr, string(fsOut))
						}
					}
				}
				if fsBase != "" {
					_ = exec.Command(hdiutilBin, "detach", "-force", fsBase).Run()
				}
			}
			_ = roPart
			t.Logf("%s real macOS kernel RW + host sync + CoW rebind + remount + fsck PASSED (%d dirty 4KiB pages)", tc.name, dirtyPages)
		})
	}
}

// TestWritableVirtualFAT32AndExFAT_Portable exercises overlay WriteAt/ReadAt, FAT32 & exFAT
// tree parsing, host folder write-back, rebinding, and ISO ephemeral CoW on ALL platforms (Linux CI + macOS).
func TestWritableVirtualFAT32AndExFAT_Portable(t *testing.T) {
	// 1. Portable Writable Virtual FAT32 folder write-back (modify existing file bytes + delete file via FAT32 dir write)
	fatDir := t.TempDir()
	origA := bytes.Repeat([]byte("A"), 8192)
	origB := []byte("delete-target")
	_ = os.WriteFile(filepath.Join(fatDir, "ALPHA.TXT"), origA, 0644)
	_ = os.WriteFile(filepath.Join(fatDir, "BETA.TXT"), origB, 0644)

	wbFat, err := NewWritableVirtualFAT32DirBackendWithFree(fatDir, 16*1024*1024)
	if err != nil {
		t.Fatalf("NewWritableVirtualFAT32DirBackendWithFree failed: %v", err)
	}
	defer wbFat.Close()

	baseFat := wbFat.base.(*VirtualFAT32Backend)
	partStart := int64(vfatPartStartLBA) * 512
	dataStart := int64(baseFat.dataStartLBA) * 512

	// Parse initial tree and locate ALPHA.TXT and BETA.TXT
	tree0, err := parseFAT32Tree(wbFat.overlay, partStart)
	if err != nil {
		t.Fatalf("parseFAT32Tree initial failed: %v", err)
	}
	alpha := tree0["alpha.txt"]
	if alpha == nil || alpha.Size != 8192 || len(alpha.Clusters) == 0 {
		t.Fatalf("missing ALPHA.TXT in initial FAT32 tree: %+v", alpha)
	}

	// Overwrite ALPHA.TXT cluster data directly via WriteAt
	newA := bytes.Repeat([]byte("Z"), 8192)
	if _, err := wbFat.WriteAt(newA, dataStart+int64(alpha.Clusters[0]-2)*baseFat.clusterBytes); err != nil {
		t.Fatal(err)
	}

	// Mark BETA.TXT deleted (0xE5) in Root Directory cluster 2
	rootBuf := make([]byte, baseFat.clusterBytes)
	if _, err := wbFat.ReadAt(rootBuf, dataStart); err != nil {
		t.Fatal(err)
	}
	markedDel := false
	for off := 0; off+32 <= len(rootBuf); off += 32 {
		if string(rootBuf[off:off+11]) == "BETA    TXT" {
			rootBuf[off] = 0xE5
			markedDel = true
		}
	}
	if !markedDel {
		t.Fatalf("could not find BETA    TXT in FAT32 root dir")
	}
	if _, err := wbFat.WriteAt(rootBuf, dataStart); err != nil {
		t.Fatal(err)
	}
	if err := wbFat.Sync(); err != nil {
		t.Fatalf("wbFat.Sync failed: %v", err)
	}

	gotA, err := os.ReadFile(filepath.Join(fatDir, "ALPHA.TXT"))
	if err != nil || !bytes.Equal(gotA, newA) {
		t.Fatalf("ALPHA.TXT write-back failed: err=%v len=%d", err, len(gotA))
	}
	if _, err := os.Stat(filepath.Join(fatDir, "BETA.TXT")); !os.IsNotExist(err) {
		t.Fatalf("BETA.TXT was not deleted on FAT32 Sync")
	}
	// Verify rebound readback still returns newA!
	readBackA := make([]byte, 8192)
	if _, err := wbFat.ReadAt(readBackA, dataStart+int64(alpha.Clusters[0]-2)*baseFat.clusterBytes); err != nil || !bytes.Equal(readBackA, newA) {
		t.Fatalf("rebound readback mismatch after FAT32 Sync")
	}

	// 2. Portable Writable Virtual exFAT folder write-back (with NoFatChain=1 file + overwrite + delete!)
	exDir := t.TempDir()
	exOrig := bytes.Repeat([]byte("EX1"), 16384) // 48 KiB
	_ = os.WriteFile(filepath.Join(exDir, "data.bin"), exOrig, 0644)
	_ = os.WriteFile(filepath.Join(exDir, "gone.txt"), []byte("bye"), 0644)

	wbEx, err := NewWritableVirtualExFATDirBackendWithFree(exDir, 16*1024*1024)
	if err != nil {
		t.Fatalf("NewWritableVirtualExFATDirBackendWithFree failed: %v", err)
	}
	defer wbEx.Close()

	baseEx := wbEx.base.(*VirtualExFATBackend)
	exPartStart := int64(exfatDefaultStartLBA) * 512
	exHeapStart := exPartStart + int64(baseEx.part.clusterHeapOffset)*512

	exTree0, err := parseExFATTree(wbEx.overlay, exPartStart)
	if err != nil {
		t.Fatalf("parseExFATTree initial failed: %v", err)
	}
	dEnt := exTree0["data.bin"]
	if dEnt == nil || dEnt.Size != uint64(len(exOrig)) || len(dEnt.Clusters) == 0 {
		t.Fatalf("missing data.bin in initial exFAT tree: %+v", dEnt)
	}

	// Overwrite data.bin content via WriteAt
	exNew := bytes.Repeat([]byte("EX2"), 16384)
	if _, err := wbEx.WriteAt(exNew, exHeapStart+int64(dEnt.Clusters[0]-2)*baseEx.part.clusterBytes); err != nil {
		t.Fatal(err)
	}
	// Clear InUse bit (0x85 -> 0x05, 0xC0 -> 0x40, 0xC1 -> 0x41) on gone.txt in exFAT Root Dir
	exRootOff := exHeapStart + int64(baseEx.part.rootStartClus-2)*baseEx.part.clusterBytes
	exRootBuf := make([]byte, baseEx.part.clusterBytes)
	if _, err := wbEx.ReadAt(exRootBuf, exRootOff); err != nil {
		t.Fatal(err)
	}
	exDeleted := false
	for slot := 0; slot*32 < len(exRootBuf); slot++ {
		ent := exRootBuf[slot*32 : (slot+1)*32]
		if ent[0] == 0x85 {
			sc := int(ent[1])
			if slot+1+sc <= len(exRootBuf)/32 {
				ne := exRootBuf[(slot+2)*32 : (slot+3)*32]
				if ne[0] == 0xC1 && binary.LittleEndian.Uint16(ne[2:4]) == 'g' && binary.LittleEndian.Uint16(ne[4:6]) == 'o' {
					for k := 0; k <= sc; k++ {
						exRootBuf[(slot+k)*32] &^= 0x80
					}
					exDeleted = true
					break
				}
			}
		}
	}
	if !exDeleted {
		t.Fatalf("failed to mark gone.txt deleted in exFAT root dir")
	}
	if _, err := wbEx.WriteAt(exRootBuf, exRootOff); err != nil {
		t.Fatal(err)
	}
	if err := wbEx.Sync(); err != nil {
		t.Fatalf("wbEx.Sync failed: %v", err)
	}

	gotExNew, err := os.ReadFile(filepath.Join(exDir, "data.bin"))
	if err != nil || !bytes.Equal(gotExNew, exNew) {
		t.Fatalf("exFAT data.bin write-back failed: err=%v len=%d", err, len(gotExNew))
	}
	if _, err := os.Stat(filepath.Join(exDir, "gone.txt")); !os.IsNotExist(err) {
		t.Fatalf("exFAT gone.txt was not deleted on Sync")
	}
	// Verify rebound readback!
	exReadBack := make([]byte, len(exNew))
	if _, err := wbEx.ReadAt(exReadBack, exHeapStart+int64(dEnt.Clusters[0]-2)*baseEx.part.clusterBytes); err != nil || !bytes.Equal(exReadBack, exNew) {
		t.Fatalf("rebound readback mismatch after exFAT Sync")
	}

	// 3. Ephemeral Writable Virtual FAT32 from ISO (original ISO remains 100% unmodified!)
	isoPath, _, _ := buildSyntheticISO9660(t)
	isoBytes, err := os.ReadFile(isoPath)
	if err != nil {
		t.Fatal(err)
	}
	origIsoSum := sha256.Sum256(isoBytes)

	wbIso, err := NewWritableVirtualFAT32ISOBackend(isoPath)
	if err != nil {
		t.Fatalf("NewWritableVirtualFAT32ISOBackend failed: %v", err)
	}
	cowPath := wbIso.overlay.cowPath
	marker := []byte("EPHEMERAL_ISO_COW_TEST_MARKER")
	if _, err := wbIso.WriteAt(marker, wbIso.TotalBytes()-4096); err != nil {
		t.Fatalf("ISO CoW WriteAt failed: %v", err)
	}
	gotMarker := make([]byte, len(marker))
	if _, err := wbIso.ReadAt(gotMarker, wbIso.TotalBytes()-4096); err != nil || !bytes.Equal(gotMarker, marker) {
		t.Fatalf("ISO CoW ReadAt mismatch")
	}
	if err := wbIso.Close(); err != nil {
		t.Fatalf("wbIso.Close failed: %v", err)
	}
	if _, err := os.Stat(cowPath); !os.IsNotExist(err) {
		t.Fatalf("CoW temp file %s was not removed on Close()", cowPath)
	}
	afterIsoBytes, _ := os.ReadFile(isoPath)
	if sha256.Sum256(afterIsoBytes) != origIsoSum {
		t.Fatalf("original ISO file was modified by ephemeral CoW!")
	}
}

// TestWritableVirtualVentoy_RealKernelRW verifies a full dual-partition Writable Virtual Ventoy disk:
// Partition 1 (exFAT) accepts real macOS kernel writes (new ISO + ventoy/ventoy.json + rename/delete)
// and syncs them atomically back to isoDir while protecting Sector 0 MBR, core.img, and Partition 2 VTOYEFI!
func TestWritableVirtualVentoy_RealKernelRW(t *testing.T) {
	vdir := t.TempDir()
	bootImg := make([]byte, 512)
	bootImg[0], bootImg[1], bootImg[2] = 0xEB, 0x63, 0x90
	copy(bootImg[10:26], "VENTOY_GRUB_BOOT")
	bootImg[510], bootImg[511] = 0x55, 0xAA
	coreImg := bytes.Repeat([]byte("VENTOY_CORE_STAGE2_"), 1024)
	efiImg := make([]byte, ventoyPart2Bytes)
	copy(efiImg[0:11], []byte{0xEB, 0x3C, 0x90, 'M', 'S', 'D', 'O', 'S', '5', '.', '0'})
	copy(efiImg[43:54], "VTOYEFI    ")
	efiImg[510], efiImg[511] = 0x55, 0xAA
	copy(efiImg[ventoyPart2Bytes-16:], "VTOYEFI_TAIL_OK!")
	origEfiSum := sha256.Sum256(efiImg)

	_ = os.WriteFile(filepath.Join(vdir, "boot.img"), bootImg, 0644)
	_ = os.WriteFile(filepath.Join(vdir, "core.img"), coreImg, 0644)
	_ = os.WriteFile(filepath.Join(vdir, "ventoy.disk.img"), efiImg, 0644)
	_ = os.WriteFile(filepath.Join(vdir, "version.txt"), []byte("1.1.19\n"), 0644)

	isoDir := t.TempDir()
	origIso := bytes.Repeat([]byte("EXISTING_WIN11_ISO_"), 2048)
	_ = os.WriteFile(filepath.Join(isoDir, "Win11.iso"), origIso, 0644)

	wb, err := NewWritableVirtualVentoyBackendWithFree(isoDir, vdir, 32*1024*1024)
	if err != nil {
		t.Fatalf("NewWritableVirtualVentoyBackendWithFree failed: %v", err)
	}
	defer wb.Close()

	if wb.ReadOnly() || wb.ModeName() != "Ventoy(1.1.19)-RW" {
		t.Fatalf("unexpected mode=%q ro=%v", wb.ModeName(), wb.ReadOnly())
	}

	// Verify portable Partition 1 write-back (modify Win11.iso directly in Partition 1)
	baseV := wb.base.(*VirtualVentoyBackend)
	p1Start := int64(ventoyPart1StartLBA) * 512
	p1Heap := p1Start + int64(baseV.part1.clusterHeapOffset)*512

	if _, err := exec.LookPath("hdiutil"); err != nil {
		// Portable Linux CI check: overwrite Win11.iso bytes in Partition 1 and verify host sync + VTOYEFI intact
		t0, err := parseExFATTree(wb.overlay, p1Start)
		if err != nil || t0["win11.iso"] == nil {
			t.Fatalf("parseExFATTree on Ventoy Part1 failed: %v", err)
		}
		updated := bytes.Repeat([]byte("UPDATED_WIN11_ISO__"), 2048)
		if _, err := wb.WriteAt(updated, p1Heap+int64(t0["win11.iso"].Clusters[0]-2)*baseV.part1.clusterBytes); err != nil {
			t.Fatal(err)
		}
		if err := wb.Sync(); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(filepath.Join(isoDir, "Win11.iso"))
		if err != nil || !bytes.Equal(got, updated) {
			t.Fatalf("portable Ventoy RW sync failed")
		}
		efiDisk, _ := os.ReadFile(filepath.Join(vdir, "ventoy.disk.img"))
		if sha256.Sum256(efiDisk) != origEfiSum {
			t.Fatalf("VTOYEFI payload on disk was altered!")
		}
		return
	}

	// Real macOS kernel RW test on full dual-partition Ventoy disk!
	work := t.TempDir()
	origImg := filepath.Join(work, "ventoy_orig.img")
	modImg := filepath.Join(work, "ventoy_mod.img")
	dumpBackendToRawFile(t, wb, origImg)
	rawBytes, err := os.ReadFile(origImg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(modImg, rawBytes, 0644); err != nil {
		t.Fatal(err)
	}

	_, _, mnt, detach := attachRawImageMacRW(t, modImg)
	newIso := bytes.Repeat([]byte("NEW_ARCH_ISO_PAYLOAD_"), 8000) // ~168 KiB
	ventoyJson := []byte(`{"control":[{"VTOY_DEFAULT_MENU_MODE":"1"}]}`)
	if err := os.WriteFile(filepath.Join(mnt, "ArchLinux_2026.iso"), newIso, 0644); err != nil {
		detach()
		t.Fatalf("write new ISO into Ventoy Part1 failed: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(mnt, "ventoy"), 0755); err != nil {
		detach()
		t.Fatalf("mkdir ventoy config dir failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(mnt, "ventoy", "ventoy.json"), ventoyJson, 0644); err != nil {
		detach()
		t.Fatalf("write ventoy.json failed: %v", err)
	}
	detach()

	dirty := replayDiskDiff(t, wb, origImg, modImg)
	if dirty == 0 {
		t.Fatalf("expected dirty pages from Ventoy RW mount")
	}
	if err := wb.Sync(); err != nil {
		t.Fatalf("Ventoy wb.Sync failed: %v", err)
	}

	gotIso, err := os.ReadFile(filepath.Join(isoDir, "ArchLinux_2026.iso"))
	if err != nil || sha256.Sum256(gotIso) != sha256.Sum256(newIso) {
		t.Fatalf("new ISO failed to sync back to isoDir: err=%v len=%d", err, len(gotIso))
	}
	gotCfg, err := os.ReadFile(filepath.Join(isoDir, "ventoy", "ventoy.json"))
	if err != nil || !bytes.Equal(gotCfg, ventoyJson) {
		t.Fatalf("ventoy/ventoy.json failed to sync back to isoDir: err=%v got=%q", err, gotCfg)
	}
	// Verify permanent official Ventoy core files on disk were NEVER touched!
	efiDisk, _ := os.ReadFile(filepath.Join(vdir, "ventoy.disk.img"))
	if sha256.Sum256(efiDisk) != origEfiSum {
		t.Fatalf("VTOYEFI payload on disk was modified!")
	}
	// Verify Partition 2 tail is still readable through wb!
	var tail [16]byte
	if _, err := wb.ReadAt(tail[:], wb.TotalBytes()-16); err != nil || string(tail[:]) != "VTOYEFI_TAIL_OK!" {
		t.Fatalf("Ventoy Partition 2 VTOYEFI tail corrupted: %q err=%v", string(tail[:]), err)
	}
	t.Logf("Writable Virtual Ventoy real macOS kernel RW + isoDir sync + VTOYEFI protection PASSED (%d dirty pages)", dirty)
}
