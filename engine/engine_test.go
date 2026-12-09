package main

import (
	"bytes"
	"encoding/binary"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// mockTransport captures SCSI Data-In & CSW replies for OptiPlex 390 compliance tests.
type mockTransport struct {
	inPackets [][]byte
	haltedIn  int
	haltedOut int
}

func (m *mockTransport) readOut(buf []byte) (int, error) { return 0, nil }
func (m *mockTransport) writeIn(buf []byte) error {
	cp := append([]byte(nil), buf...)
	m.inPackets = append(m.inPackets, cp)
	return nil
}
func (m *mockTransport) haltIn()          { m.haltedIn++ }
func (m *mockTransport) haltOut()         { m.haltedOut++ }
func (m *mockTransport) isStopping() bool { return false }

// buildSyntheticISO9660 creates a real ISO9660 image with nested dirs, LFN-like names,
// and a fake BOOTMGR + EFI/BOOT/BOOTX64.EFI payload to test our Zero-Copy Virtual FAT32!
func buildSyntheticISO9660(t *testing.T) (string, []byte, []byte) {
	t.Helper()
	// Sectors:
	//  0..15: system area (zeros)
	//  16: PVD
	//  17: VD Terminator
	//  18: Root dir
	//  19: EFI dir
	//  20: EFI/BOOT dir
	//  21..24: bootmgr (8192 bytes, 4 ISO sectors)
	//  25..26: bootx64.efi (3000 bytes, 2 ISO sectors)
	//  27..30: sources_readme.txt (5000 bytes)
	totalSecs := 32
	iso := make([]byte, totalSecs*2048)

	bootmgrData := bytes.Repeat([]byte("WIN_BOOTMGR_TEST_DATA_1234567890"), 256) // 8192 bytes
	efiData := bytes.Repeat([]byte("UEFI_BOOTX64_EFI_PAYLOAD!"), 120)          // 3000 bytes
	copy(iso[21*2048:], bootmgrData)
	copy(iso[25*2048:], efiData)

	writeDirRec := func(buf []byte, off int, lba, size uint32, isDir bool, name string) int {
		nb := []byte(name)
		recLen := 33 + len(nb)
		if recLen%2 == 1 {
			recLen++
		}
		buf[off] = byte(recLen)
		binary.LittleEndian.PutUint32(buf[off+2:off+6], lba)
		binary.BigEndian.PutUint32(buf[off+6:off+10], lba)
		binary.LittleEndian.PutUint32(buf[off+10:off+14], size)
		binary.BigEndian.PutUint32(buf[off+14:off+18], size)
		if isDir {
			buf[off+25] = 0x02
		}
		buf[off+32] = byte(len(nb))
		copy(buf[off+33:], nb)
		return off + recLen
	}

	// Root dir @ sector 18
	off := 0
	off = writeDirRec(iso[18*2048:], off, 18, 2048, true, "\x00")
	off = writeDirRec(iso[18*2048:], off, 18, 2048, true, "\x01")
	off = writeDirRec(iso[18*2048:], off, 19, 2048, true, "EFI")
	off = writeDirRec(iso[18*2048:], off, 21, uint32(len(bootmgrData)), false, "BOOTMGR;1")
	_ = writeDirRec(iso[18*2048:], off, 25, uint32(len(efiData)), false, "LONG_FILENAME_DOCUMENT.TXT;1")

	// EFI dir @ sector 19
	off = 0
	off = writeDirRec(iso[19*2048:], off, 19, 2048, true, "\x00")
	off = writeDirRec(iso[19*2048:], off, 18, 2048, true, "\x01")
	_ = writeDirRec(iso[19*2048:], off, 20, 2048, true, "BOOT")

	// EFI/BOOT dir @ sector 20
	off = 0
	off = writeDirRec(iso[20*2048:], off, 20, 2048, true, "\x00")
	off = writeDirRec(iso[20*2048:], off, 19, 2048, true, "\x01")
	_ = writeDirRec(iso[20*2048:], off, 25, uint32(len(efiData)), false, "BOOTX64.EFI;1")

	// PVD @ sector 16
	pvd := iso[16*2048 : 17*2048]
	pvd[0] = 1
	copy(pvd[1:6], "CD001")
	pvd[6] = 1
	copy(pvd[40:72], "WIN2022_TEST                    ")
	binary.LittleEndian.PutUint32(pvd[80:84], uint32(totalSecs))
	binary.LittleEndian.PutUint16(pvd[128:130], 2048)
	// Root directory record at PVD[156:190]
	writeDirRec(pvd, 156, 18, 2048, true, "\x00")

	// Terminator @ sector 17
	term := iso[17*2048 : 18*2048]
	term[0] = 255
	copy(term[1:6], "CD001")
	term[6] = 1

	p := filepath.Join(t.TempDir(), "test_win.iso")
	if err := os.WriteFile(p, iso, 0644); err != nil {
		t.Fatal(err)
	}
	return p, bootmgrData, efiData
}

func TestOptiPlex390HardeningRules(t *testing.T) {
	isoPath, _, _ := buildSyntheticISO9660(t)
	vfat, err := NewVirtualFAT32Backend(isoPath)
	if err != nil {
		t.Fatalf("NewVirtualFAT32Backend: %v", err)
	}
	defer vfat.Close()

	tr := &mockTransport{}
	eng := &botEngine{
		tr:     tr,
		luns:   []*lunUnit{{index: 0, path: isoPath, backend: vfat}},
		maxLun: 0,
		ioBuf:  make([]byte, ioChunkBytes),
	}

	// 1. First TEST UNIT READY must return GOOD immediately (no UNIT ATTENTION)
	cdbTur := make([]byte, 16)
	eng.processCommand(0x1111, 0, false, 0, 6, cdbTur)
	if len(tr.inPackets) != 1 || tr.inPackets[0][12] != cswStatusGood {
		t.Fatalf("TUR failed: pkts=%d", len(tr.inPackets))
	}

	// 2. OptiPlex 390 Legacy16Rom (0x8cd6) exact command:
	//    MODE SENSE(10) Page 0x05, allocLen=0x28 (40 bytes), cblen=12!
	tr.inPackets = nil
	tr.haltedIn = 0
	cdbMs := []byte{0x5A, 0x00, 0x05, 0x00, 0x00, 0x00, 0x00, 0x00, 0x28, 0x00, 0x00, 0x00, 0, 0, 0, 0}
	eng.processCommand(0x4D4F4453, 0x28, true, 0, 12, cdbMs)
	if tr.haltedIn != 0 {
		t.Fatalf("MODE SENSE(10) Page 0x05 must NEVER stall Bulk-IN! haltedIn=%d", tr.haltedIn)
	}
	if len(tr.inPackets) != 2 {
		t.Fatalf("expected Data+CSW (2 pkts), got %d", len(tr.inPackets))
	}
	data := tr.inPackets[0]
	csw := tr.inPackets[1]
	if len(data) != 0x28 {
		t.Fatalf("expected 40B MODE SENSE(10) Page 0x05, got %d", len(data))
	}
	if data[8] != 0x05 || data[9] != 0x1E {
		t.Fatalf("invalid Page 0x05 header: %x %x", data[8], data[9])
	}
	if data[12] == 0 || data[13] == 0 || binary.BigEndian.Uint16(data[16:18]) == 0 {
		t.Fatalf("invalid CHS geometry in Page 0x05: H=%d S=%d C=%d", data[12], data[13], binary.BigEndian.Uint16(data[16:18]))
	}
	if binary.LittleEndian.Uint32(csw[8:12]) != 0 || csw[12] != cswStatusGood {
		t.Fatalf("CSW must have residue=0 status=GOOD, got res=%d st=%d", binary.LittleEndian.Uint32(csw[8:12]), csw[12])
	}

	// 3. Legacy16Rom 10-byte padded REQUEST SENSE must return exact requested length with residue=0
	tr.inPackets = nil
	cdbRs := []byte{0x03, 0x00, 0x00, 0x00, 0x12, 0x00, 0x00, 0x00, 0x00, 0x00, 0, 0, 0, 0, 0, 0}
	eng.processCommand(0x2222, 0x12, true, 0, 10, cdbRs)
	if tr.haltedIn != 0 || len(tr.inPackets) != 2 || len(tr.inPackets[0]) != 18 || tr.inPackets[1][12] != cswStatusGood {
		t.Fatalf("REQUEST SENSE failed: halts=%d pkts=%d", tr.haltedIn, len(tr.inPackets))
	}

	// 4. Short metadata zero-padding (e.g. host asks 64B for 36B INQUIRY -> padded to 64B, residue=0, zero STALL!)
	tr.inPackets = nil
	cdbInq := []byte{0x12, 0x00, 0x00, 0x00, 0x40, 0x00, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	eng.processCommand(0x3333, 64, true, 0, 6, cdbInq)
	if tr.haltedIn != 0 || len(tr.inPackets) != 2 || len(tr.inPackets[0]) != 64 || binary.LittleEndian.Uint32(tr.inPackets[1][8:12]) != 0 {
		t.Fatalf("64B INQUIRY padding failed: halts=%d len=%d", tr.haltedIn, len(tr.inPackets[0]))
	}
}

func TestVirtualFAT32AndFsckMsdos(t *testing.T) {
	isoPath, bootmgrData, efiData := buildSyntheticISO9660(t)
	vfat, err := NewVirtualFAT32Backend(isoPath)
	if err != nil {
		t.Fatalf("NewVirtualFAT32Backend: %v", err)
	}
	defer vfat.Close()

	// Verify MBR + VBR signatures
	mbr := make([]byte, 512)
	if _, err := vfat.ReadAt(mbr, 0); err != nil {
		t.Fatal(err)
	}
	if mbr[510] != 0x55 || mbr[511] != 0xAA || mbr[446] != 0x80 || mbr[450] != 0x0C {
		t.Fatalf("invalid MBR: sig=%x%x boot=%x type=%x", mbr[510], mbr[511], mbr[446], mbr[450])
	}
	vbr := make([]byte, 512)
	if _, err := vfat.ReadAt(vbr, vfatPartStartLBA*512); err != nil {
		t.Fatal(err)
	}
	if string(vbr[82:90]) != "FAT32   " || vbr[510] != 0x55 || vbr[511] != 0xAA {
		t.Fatalf("invalid FAT32 VBR: fstype=%q", string(vbr[82:90]))
	}

	// Verify exact file data is readable at its allocated FAT32 cluster offsets
	foundBootmgr := false
	foundEfi := false
	dataStart := int64(vfat.dataStartLBA) * 512
	for _, r := range vfat.runs {
		if r.Kind != runISO {
			continue
		}
		buf := make([]byte, int(r.NumClus)*vfatClusterBytes)
		off := dataStart + int64(r.StartClus-2)*vfatClusterBytes
		if _, err := vfat.ReadAt(buf, off); err != nil {
			t.Fatal(err)
		}
		if bytes.HasPrefix(buf, bootmgrData) {
			foundBootmgr = true
		}
		if bytes.HasPrefix(buf, efiData) {
			foundEfi = true
		}
	}
	if !foundBootmgr || !foundEfi {
		t.Fatalf("expected zero-copy extents in FAT32 data area: bootmgr=%v efi=%v", foundBootmgr, foundEfi)
	}

	// On macOS, dump the partition (only ~133MB sparse-friendly in TempDir) and run REAL `fsck_msdos -n`!
	fsckPath, err := exec.LookPath("fsck_msdos")
	if err != nil {
		fsckPath, err = exec.LookPath("fsck.fat")
	}
	if err == nil {
		partImg := filepath.Join(t.TempDir(), "part.fat32")
		f, err := os.Create(partImg)
		if err != nil {
			t.Fatal(err)
		}
		partBytes := int64(vfat.partSectors) * 512
		if err := f.Truncate(partBytes); err != nil {
			t.Fatal(err)
		}
		// Copy metadata + used clusters (up to 4 MB covers reserved + FAT1 + FAT2 + all used data!)
		chunk := make([]byte, 256*1024)
		writeLimit := int64(vfat.dataStartLBA-vfatPartStartLBA)*512 + 256*1024
		if writeLimit > partBytes {
			writeLimit = partBytes
		}
		for pos := int64(0); pos < writeLimit; pos += int64(len(chunk)) {
			want := int64(len(chunk))
			if pos+want > writeLimit {
				want = writeLimit - pos
			}
			if _, err := vfat.ReadAt(chunk[:want], int64(vfatPartStartLBA)*512+pos); err != nil {
				t.Fatal(err)
			}
			if _, err := f.WriteAt(chunk[:want], pos); err != nil {
				t.Fatal(err)
			}
		}
		_ = f.Close()

		out, err := exec.Command(fsckPath, "-n", partImg).CombinedOutput()
		if err != nil {
			t.Fatalf("%s -n failed: %v\nOutput:\n%s", filepath.Base(fsckPath), err, string(out))
		}
		t.Logf("%s -n PASSED:\n%s", filepath.Base(fsckPath), string(out))
	}
}

func TestBotEngineDynamicEnableDisableReenable(t *testing.T) {
	ffsDir := t.TempDir()
	ep1 := filepath.Join(ffsDir, "ep1")
	ep2 := filepath.Join(ffsDir, "ep2")
	if err := os.WriteFile(ep1, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(ep2, nil, 0600); err != nil {
		t.Fatal(err)
	}

	eng := &botEngine{
		ep0Fd:  -1,
		ffsDir: ffsDir,
		ioBuf:  make([]byte, 4096),
	}
	eng.stateCond = sync.NewCond(&eng.stateMu)

	done := make(chan struct{})
	go func() {
		defer close(done)
		eng.runBulkLoop()
	}()

	// Before FUNCTIONFS_ENABLE, endpoints must NOT be opened.
	time.Sleep(20 * time.Millisecond)
	eng.stateMu.Lock()
	activeBefore := eng.bulkSessionActive
	eng.stateMu.Unlock()
	if activeBefore {
		t.Fatalf("expected bulkSessionActive=false before FUNCTIONFS_ENABLE")
	}

	// Cycle ENABLE -> UNBIND/DISABLE twice to verify dynamic ep1/ep2 lifecycle under -race.
	for cycle := 0; cycle < 2; cycle++ {
		eng.setEnabled(true)
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			eng.stateMu.Lock()
			active := eng.bulkSessionActive
			eng.stateMu.Unlock()
			if active {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		eng.deactivateAndCloseEndpoints()
		eng.stateMu.Lock()
		activeAfter := eng.bulkSessionActive
		eng.stateMu.Unlock()
		if activeAfter {
			t.Fatalf("cycle %d: expected bulkSessionActive=false after deactivateAndCloseEndpoints", cycle)
		}
	}

	eng.stopping.Store(true)
	eng.deactivateAndCloseEndpoints()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatalf("runBulkLoop did not exit cleanly after stop")
	}
}
