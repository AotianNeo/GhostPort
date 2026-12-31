package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ==================== SCSI / USB BOT Constants ====================

const (
	cbwSignature = 0x43425355 // "USBC"
	cswSignature = 0x53425355 // "USBS"
	cbwSize      = 31
	cswSize      = 13

	cswStatusGood       = 0
	cswStatusFailed     = 1
	cswStatusPhaseError = 2

	ioChunkBytes     = 1024 * 1024
	maxMetaPadBytes  = 4096
	maxPacketFS      = 64
	maxPacketHS      = 512
)

// ==================== LUN Unit ====================

type lunUnit struct {
	index   int
	path    string
	backend BlockBackend

	senseMu  sync.Mutex
	senseKey byte
	asc      byte
	ascq     byte
}

func (u *lunUnit) setSense(sk, asc, ascq byte) {
	u.senseMu.Lock()
	u.senseKey = sk
	u.asc = asc
	u.ascq = ascq
	u.senseMu.Unlock()
}

func (u *lunUnit) takeSense() (byte, byte, byte) {
	u.senseMu.Lock()
	sk, asc, ascq := u.senseKey, u.asc, u.ascq
	u.senseKey, u.asc, u.ascq = 0, 0, 0
	u.senseMu.Unlock()
	return sk, asc, ascq
}

func (u *lunUnit) clearSense() {
	u.setSense(0, 0, 0)
}

func (u *lunUnit) isOptical() bool { return u.backend.IsOptical() }
func (u *lunUnit) isRO() bool      { return u.backend.ReadOnly() }
func (u *lunUnit) blkSize() uint32 { return u.backend.BlockSize() }
func (u *lunUnit) numBlks() uint64 { return u.backend.NumBlocks() }

// ==================== Transport Interface (Testable!) ====================

type bulkTransport interface {
	readOut(buf []byte) (int, error)
	writeIn(buf []byte) error
	haltIn()
	haltOut()
	isStopping() bool
}

type ffsTransport struct {
	epIn      int
	epOut     int
	stopping  *atomic.Bool
	activeTid *atomic.Int32
}

func (t *ffsTransport) readOut(buf []byte) (int, error) {
	if t.epOut < 0 {
		return -1, syscall.ESHUTDOWN
	}
	return rawBulkReadPinned(t.epOut, buf)
}
func (t *ffsTransport) writeIn(buf []byte) error {
	if t.epIn < 0 {
		return syscall.ESHUTDOWN
	}
	return writeBulkAllPinned(t.epIn, buf)
}
func (t *ffsTransport) haltIn() {
	if t.epIn >= 0 {
		haltEndpoint(t.epIn, true)
	}
}
func (t *ffsTransport) haltOut() {
	if t.epOut >= 0 {
		haltEndpoint(t.epOut, false)
	}
}
func (t *ffsTransport) isStopping() bool { return t.stopping.Load() }

// ==================== BOT / SCSI Engine ====================

type botEngine struct {
	ep0Fd  int
	ffsDir string // non-empty in production FunctionFS mode -> dynamic ep1/ep2 open on ENABLE, close on DISABLE/UNBIND
	tr     bulkTransport

	luns     []*lunUnit
	maxLun   byte
	verbose  bool
	wakeLock *usbWakeLock

	stateMu           sync.Mutex
	stateCond         *sync.Cond
	enabled           bool
	enableGen         uint64
	bulkSessionActive bool
	stopping          atomic.Bool
	bulkTid           atomic.Int32
	activeBulkGen     uint64
	loggedInqGen      uint64
	loggedCapGen      uint64
	loggedReadGen     uint64

	ioBuf []byte
}

func (e *botEngine) setEnabled(en bool) {
	e.stateMu.Lock()
	if en {
		e.enableGen++
	}
	e.enabled = en
	e.stateCond.Broadcast()
	e.stateMu.Unlock()
}

func (e *botEngine) deactivateAndCloseEndpoints() {
	e.setEnabled(false)
	if e.ffsDir == "" {
		return
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		e.stateMu.Lock()
		active := e.bulkSessionActive
		e.stateMu.Unlock()
		if !active {
			return
		}
		if tid := e.bulkTid.Load(); tid > 0 {
			kickThread(int(tid))
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (e *botEngine) isGenActive(gen uint64) bool {
	if e.stopping.Load() {
		return false
	}
	e.stateMu.Lock()
	active := e.enabled && e.enableGen == gen
	e.stateMu.Unlock()
	return active
}

func (e *botEngine) waitEnabledGen(lastGen uint64) (uint64, bool) {
	e.stateMu.Lock()
	defer e.stateMu.Unlock()
	for (!e.enabled || e.enableGen <= lastGen) && !e.stopping.Load() {
		e.stateCond.Wait()
	}
	if e.stopping.Load() {
		return 0, false
	}
	e.bulkSessionActive = true
	return e.enableGen, true
}

func (e *botEngine) finishBulkSession() {
	e.stateMu.Lock()
	e.bulkSessionActive = false
	e.stateCond.Broadcast()
	e.stateMu.Unlock()
}

func (e *botEngine) resetAllLuns() {
	for _, u := range e.luns {
		if u != nil {
			u.clearSense()
		}
	}
}

func (e *botEngine) syncAllLuns() {
	for _, u := range e.luns {
		if u != nil && u.backend != nil {
			_ = u.backend.Sync()
		}
	}
}

func (e *botEngine) runBulkLoop() {
	// Rule: 1024-byte CBW buffer tolerates 64B/512B/1024B endpoint transfers cleanly
	var cbw [1024]byte
	var lastGen uint64
	for !e.stopping.Load() {
		curGen, ok := e.waitEnabledGen(lastGen)
		if !ok {
			return
		}
		lastGen = curGen
		e.activeBulkGen = curGen

		// Dynamic FunctionFS endpoint ownership: ONLY open ep1/ep2 upon FUNCTIONFS_ENABLE
		// and ALWAYS close them immediately upon FUNCTIONFS_DISABLE/FUNCTIONFS_UNBIND/ESHUTDOWN
		// so kernel functionfs_unbind() NEVER deadlocks holding gi->lock!
		var ft *ffsTransport
		if e.ffsDir != "" {
			if !e.isGenActive(curGen) {
				e.finishBulkSession()
				continue
			}
			epInFd, err := syscall.Open(filepath.Join(e.ffsDir, "ep1"), syscall.O_RDWR, 0)
			if err != nil {
				if !e.stopping.Load() && e.isGenActive(curGen) {
					log.Printf("[bulk] open ep1 failed: %v", err)
				}
				e.finishBulkSession()
				continue
			}
			if !e.isGenActive(curGen) {
				_ = syscall.Close(epInFd)
				e.finishBulkSession()
				continue
			}
			epOutFd, err := syscall.Open(filepath.Join(e.ffsDir, "ep2"), syscall.O_RDWR, 0)
			if err != nil {
				_ = syscall.Close(epInFd)
				if !e.stopping.Load() && e.isGenActive(curGen) {
					log.Printf("[bulk] open ep2 failed: %v", err)
				}
				e.finishBulkSession()
				continue
			}
			ft = &ffsTransport{epIn: epInFd, epOut: epOutFd, stopping: &e.stopping, activeTid: &e.bulkTid}
			e.tr = ft
		}

		unpin := pinBulkThread(&e.bulkTid)
		for e.isGenActive(curGen) {
			n, err := e.tr.readOut(cbw[:])
			if err != nil {
				if e.stopping.Load() || !e.isGenActive(curGen) {
					break
				}
				if errors.Is(err, syscall.ESHUTDOWN) || errors.Is(err, syscall.ENODEV) ||
					errors.Is(err, syscall.EBADF) {
					// Endpoint was disabled/unbound by kernel -> close ep1/ep2 immediately and await next ENABLE!
					break
				}
				if errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
					errors.Is(err, syscall.EAGAIN) || errors.Is(err, syscall.EINTR) {
					continue
				}
				log.Printf("[bulk] cbw read error: %v", err)
				continue
			}
			if n < cbwSize {
				log.Printf("[bulk] short CBW length=%d, stalling bulk endpoints", n)
				e.tr.haltIn()
				e.tr.haltOut()
				continue
			}
			sig := binary.LittleEndian.Uint32(cbw[0:4])
			if sig != cbwSignature {
				log.Printf("[bulk] invalid CBW signature=0x%08x (len=%d)", sig, n)
				e.tr.haltIn()
				e.tr.haltOut()
				continue
			}

			tag := binary.LittleEndian.Uint32(cbw[4:8])
			dataLen := binary.LittleEndian.Uint32(cbw[8:12])
			flags := cbw[12]
			lunIdx := int(cbw[13] & 0x0F)
			cbLen := int(cbw[14] & 0x1F)
			if cbLen == 0 || cbLen > 16 {
				cbLen = 16
			}
			cdb := cbw[15 : 15+16]
			dirIn := (flags & 0x80) != 0

			e.processCommand(tag, dataLen, dirIn, lunIdx, cbLen, cdb)
		}
		unpin()

		if ft != nil {
			_ = syscall.Close(ft.epIn)
			_ = syscall.Close(ft.epOut)
			ft.epIn = -1
			ft.epOut = -1
		}
		e.finishBulkSession()
	}
}

func (e *botEngine) sendCSW(tag, residue uint32, status byte) {
	var csw [cswSize]byte
	binary.LittleEndian.PutUint32(csw[0:4], cswSignature)
	binary.LittleEndian.PutUint32(csw[4:8], tag)
	binary.LittleEndian.PutUint32(csw[8:12], residue)
	csw[12] = status
	if err := e.tr.writeIn(csw[:]); err != nil {
		if !e.tr.isStopping() && !errors.Is(err, syscall.ESHUTDOWN) {
			log.Printf("[bulk] CSW write error: %v", err)
		}
	}
}

// sendMetaReply implements OptiPlex 390 Hardening Rule #5:
//   - For successful SCSI metadata commands (expected <= 4096), zero-pad short replies
//     up to exact `expected` length so dCSWDataResidue == 0, ZERO STALL, ZERO ZLP!
//   - This guarantees exact USB packet count parity with Dell Legacy16Rom (0x8607..0x8614)
//     software DATA0/DATA1 toggle calculation at BOTH 64B FS and 512B HS!
//   - For error replies (status != GOOD) or large transfers, halt Bulk-IN cleanly if
//     sent == 0 or exact 64B/512B packet boundary while residue > 0.
func (e *botEngine) sendMetaReply(tag, expected uint32, data []byte, status byte) {
	if expected == 0 {
		e.sendCSW(tag, 0, status)
		return
	}
	if status == cswStatusGood && expected <= maxMetaPadBytes {
		out := data
		if uint32(len(out)) > expected {
			out = out[:expected]
		} else if uint32(len(out)) < expected {
			padded := make([]byte, expected)
			copy(padded, out)
			out = padded
		}
		if err := e.tr.writeIn(out); err != nil {
			if !e.tr.isStopping() && !errors.Is(err, syscall.ESHUTDOWN) {
				log.Printf("[bulk] meta data-in write error: %v", err)
			}
			return
		}
		e.sendCSW(tag, 0, cswStatusGood)
		return
	}
	e.sendReplyRaw(tag, expected, data, status)
}

func (e *botEngine) sendReplyRaw(tag, expected uint32, data []byte, status byte) {
	if expected == 0 {
		e.sendCSW(tag, 0, status)
		return
	}
	n := uint32(len(data))
	if n > expected {
		n = expected
	}
	if n > 0 {
		if err := e.tr.writeIn(data[:n]); err != nil {
			if !e.tr.isStopping() && !errors.Is(err, syscall.ESHUTDOWN) {
				log.Printf("[bulk] data-in write error: %v", err)
			}
			return
		}
	}
	residue := expected - n
	// Check both 64B (FS) and 512B (HS) packet boundaries when short transfer cannot emit ZLP
	if residue > 0 && (n == 0 || (n%maxPacketFS == 0)) {
		if e.verbose {
			log.Printf("[bulk] halting Bulk-IN for short/empty reply (sent=%d expected=%d status=%d)", n, expected, status)
		}
		e.tr.haltIn()
	}
	e.sendCSW(tag, residue, status)
}

func (e *botEngine) drainOut(remaining uint32) error {
	for remaining > 0 {
		want := remaining
		if want > uint32(len(e.ioBuf)) {
			want = uint32(len(e.ioBuf))
		}
		n, err := e.tr.readOut(e.ioBuf[:want])
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.EOF
		}
		if uint32(n) >= remaining {
			return nil
		}
		remaining -= uint32(n)
	}
	return nil
}

func (e *botEngine) readExactOut(buf []byte) error {
	off := 0
	for off < len(buf) {
		n, err := e.tr.readOut(buf[off:])
		if err != nil {
			return err
		}
		if n == 0 {
			return io.EOF
		}
		off += n
	}
	return nil
}

func (e *botEngine) processCommand(tag, dataLen uint32, dirIn bool, lunIdx, cbLen int, cdb []byte) {
	op := cdb[0]
	if e.verbose {
		log.Printf("[scsi] lun=%d op=0x%02x dirIn=%v len=%d cblen=%d cdb=%x",
			lunIdx, op, dirIn, dataLen, cbLen, cdb[:minInt(cbLen, 12)])
	}

	var u *lunUnit
	if lunIdx >= 0 && lunIdx < len(e.luns) {
		u = e.luns[lunIdx]
	}

	// INQUIRY & REPORT LUNS work even on unmapped LUNs per SPC-3
	if op == 0x12 {
		e.handleInquiry(u, tag, dataLen, cdb)
		return
	}
	if op == 0xA0 {
		e.handleReportLuns(tag, dataLen)
		return
	}

	if u == nil {
		if dataLen > 0 {
			if dirIn {
				e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
			} else {
				_ = e.drainOut(dataLen)
				e.sendCSW(tag, dataLen, cswStatusFailed)
			}
			return
		}
		e.sendCSW(tag, 0, cswStatusFailed)
		return
	}

	switch op {
	case 0x00: // TEST UNIT READY — Rule #3: always immediate GOOD (zero UNIT ATTENTION loop!)
		e.sendCSW(tag, 0, cswStatusGood)

	case 0x03: // REQUEST SENSE (tolerates 6B, 10B, 12B padded CDBs from Dell Legacy16Rom!)
		sk, asc, ascq := u.takeSense()
		var sense [18]byte
		sense[0] = 0x70 // Current error, fixed format
		sense[2] = sk
		sense[7] = 10 // Additional sense length
		sense[12] = asc
		sense[13] = ascq
		alloc := uint32(cdb[4])
		if alloc == 0 || alloc > 18 {
			alloc = 18
		}
		e.sendMetaReply(tag, dataLen, sense[:alloc], cswStatusGood)

	case 0x1B: // START STOP UNIT — flush writable virtual drives cleanly on stop/eject!
		if (cdb[4] & 0x01) == 0 {
			_ = u.backend.Sync()
		}
		e.sendCSW(tag, 0, cswStatusGood)

	case 0x1D: // SEND DIAGNOSTIC (self-test no-op success)
		if !dirIn && dataLen > 0 {
			_ = e.drainOut(dataLen)
		}
		e.sendCSW(tag, 0, cswStatusGood)

	case 0x1E: // PREVENT ALLOW MEDIUM REMOVAL
		e.sendCSW(tag, 0, cswStatusGood)

	case 0x2F: // VERIFY (10)
		e.sendCSW(tag, 0, cswStatusGood)

	case 0x35: // SYNCHRONIZE CACHE (10)
		_ = u.backend.Sync()
		e.sendCSW(tag, 0, cswStatusGood)

	case 0x15, 0x55: // MODE SELECT (6) / MODE SELECT (10) — drain & succeed cleanly
		if !dirIn && dataLen > 0 {
			_ = e.drainOut(dataLen)
		}
		e.sendCSW(tag, 0, cswStatusGood)

	case 0x25: // READ CAPACITY (10)
		if !e.verbose && e.loggedCapGen != e.activeBulkGen {
			e.loggedCapGen = e.activeBulkGen
			log.Printf("[scsi] host READ_CAPACITY(10) lun=%d blocks=%d blkSize=%d", lunIdx, u.numBlks(), u.blkSize())
		}
		var resp [8]byte
		lastLba := u.numBlks() - 1
		if lastLba > 0xFFFFFFFF {
			lastLba = 0xFFFFFFFF
		}
		binary.BigEndian.PutUint32(resp[0:4], uint32(lastLba))
		binary.BigEndian.PutUint32(resp[4:8], u.blkSize())
		e.sendMetaReply(tag, dataLen, resp[:], cswStatusGood)

	case 0x9E: // SERVICE ACTION IN (16) -> READ CAPACITY (16)
		if (cdb[1] & 0x1F) == 0x10 {
			var resp [32]byte
			binary.BigEndian.PutUint64(resp[0:8], u.numBlks()-1)
			binary.BigEndian.PutUint32(resp[8:12], u.blkSize())
			e.sendMetaReply(tag, dataLen, resp[:], cswStatusGood)
		} else {
			u.setSense(0x05, 0x24, 0x00)
			e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
		}

	case 0x23: // READ FORMAT CAPACITIES (MMC / UFI)
		var resp [12]byte
		resp[3] = 8
		blocks := u.numBlks()
		if blocks > 0xFFFFFFFF {
			blocks = 0xFFFFFFFF
		}
		bs := u.blkSize()
		binary.BigEndian.PutUint32(resp[4:8], uint32(blocks))
		resp[8] = 0x02 // Formatted Media
		resp[9] = byte((bs >> 16) & 0xFF)
		resp[10] = byte((bs >> 8) & 0xFF)
		resp[11] = byte(bs & 0xFF)
		e.sendMetaReply(tag, dataLen, resp[:], cswStatusGood)

	case 0x08: // READ (6)
		lba := uint64(cdb[1]&0x1F)<<16 | uint64(cdb[2])<<8 | uint64(cdb[3])
		cnt := uint64(cdb[4])
		if cnt == 0 {
			cnt = 256
		}
		e.handleReadBlocks(u, tag, dataLen, lba, cnt)

	case 0x28: // READ (10)
		lba := uint64(binary.BigEndian.Uint32(cdb[2:6]))
		cnt := uint64(binary.BigEndian.Uint16(cdb[7:9]))
		if !e.verbose && e.loggedReadGen != e.activeBulkGen {
			e.loggedReadGen = e.activeBulkGen
			log.Printf("[scsi] host first READ(10) lun=%d lba=%d cnt=%d", lunIdx, lba, cnt)
		}
		e.handleReadBlocks(u, tag, dataLen, lba, cnt)

	case 0xA8: // READ (12)
		lba := uint64(binary.BigEndian.Uint32(cdb[2:6]))
		cnt := uint64(binary.BigEndian.Uint32(cdb[6:10]))
		e.handleReadBlocks(u, tag, dataLen, lba, cnt)

	case 0x88: // READ (16)
		lba := binary.BigEndian.Uint64(cdb[2:10])
		cnt := uint64(binary.BigEndian.Uint32(cdb[10:14]))
		e.handleReadBlocks(u, tag, dataLen, lba, cnt)

	case 0x0A: // WRITE (6)
		lba := uint64(cdb[1]&0x1F)<<16 | uint64(cdb[2])<<8 | uint64(cdb[3])
		cnt := uint64(cdb[4])
		if cnt == 0 {
			cnt = 256
		}
		e.handleWriteBlocks(u, tag, dataLen, lba, cnt)

	case 0x2A: // WRITE (10)
		lba := uint64(binary.BigEndian.Uint32(cdb[2:6]))
		cnt := uint64(binary.BigEndian.Uint16(cdb[7:9]))
		e.handleWriteBlocks(u, tag, dataLen, lba, cnt)

	case 0xAA: // WRITE (12)
		lba := uint64(binary.BigEndian.Uint32(cdb[2:6]))
		cnt := uint64(binary.BigEndian.Uint32(cdb[6:10]))
		e.handleWriteBlocks(u, tag, dataLen, lba, cnt)

	case 0x8A: // WRITE (16)
		lba := binary.BigEndian.Uint64(cdb[2:10])
		cnt := uint64(binary.BigEndian.Uint32(cdb[10:14]))
		e.handleWriteBlocks(u, tag, dataLen, lba, cnt)

	case 0x1A: // MODE SENSE (6)
		e.handleModeSense(u, tag, dataLen, cdb, false)

	case 0x5A: // MODE SENSE (10)
		e.handleModeSense(u, tag, dataLen, cdb, true)

	case 0x43: // READ TOC / PMA / ATIP
		e.handleReadTOC(u, tag, dataLen, cdb)

	case 0x46: // GET CONFIGURATION
		e.handleGetConfiguration(u, tag, dataLen, cdb)

	case 0x4A: // GET EVENT STATUS NOTIFICATION
		e.handleGetEventStatus(u, tag, dataLen, cdb)

	case 0x51: // READ DISC INFORMATION
		e.handleReadDiscInfo(u, tag, dataLen, cdb)

	case 0x52: // READ TRACK INFORMATION
		e.handleReadTrackInfo(u, tag, dataLen, cdb)

	case 0xAD: // READ DVD STRUCTURE
		e.handleReadDvdStructure(u, tag, dataLen, cdb)

	case 0xBD: // MECHANISM STATUS
		var resp [8]byte
		e.sendMetaReply(tag, dataLen, resp[:], cswStatusGood)

	case 0x42: // READ SUB-CHANNEL
		var resp [4]byte
		resp[1] = 0x15
		e.sendMetaReply(tag, dataLen, resp[:], cswStatusGood)

	case 0x5C: // READ BUFFER CAPACITY
		var resp [12]byte
		binary.BigEndian.PutUint16(resp[0:2], 10)
		binary.BigEndian.PutUint32(resp[4:8], 8*1024*1024)
		e.sendMetaReply(tag, dataLen, resp[:], cswStatusGood)

	case 0xBB: // SET CD SPEED
		e.sendCSW(tag, 0, cswStatusGood)

	default:
		if e.verbose {
			log.Printf("[scsi] unsupported opcode 0x%02x (lun=%d len=%d dirIn=%v)", op, lunIdx, dataLen, dirIn)
		}
		u.setSense(0x05, 0x20, 0x00)
		if dataLen > 0 {
			if dirIn {
				e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
			} else {
				_ = e.drainOut(dataLen)
				e.sendCSW(tag, dataLen, cswStatusFailed)
			}
		} else {
			e.sendCSW(tag, 0, cswStatusFailed)
		}
	}
}

// ==================== SCSI Command Implementations ====================

func (e *botEngine) handleInquiry(u *lunUnit, tag, dataLen uint32, cdb []byte) {
	evpd := (cdb[1] & 0x01) != 0
	pageCode := cdb[2]
	alloc := uint32(cdb[4])
	if cdb[3] != 0 {
		alloc = uint32(binary.BigEndian.Uint16(cdb[3:5]))
	}
	if alloc == 0 || alloc > dataLen {
		alloc = dataLen
	}

	var pdt byte = 0x7F
	isOpt := false
	lunNum := 0
	if u != nil {
		isOpt = u.isOptical()
		lunNum = u.index
		if isOpt {
			pdt = 0x05 // CD/DVD-ROM
		} else {
			pdt = 0x00 // Direct-Access Block Device (USB-HDD / Virtual FAT32)
		}
	}

	if evpd {
		switch pageCode {
		case 0x00:
			resp := []byte{pdt, 0x00, 0x00, 0x03, 0x00, 0x80, 0x83}
			e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
			return
		case 0x80:
			sn := fmt.Sprintf("GHOSTPORT100%02d", lunNum)
			resp := make([]byte, 4+len(sn))
			resp[0] = pdt
			resp[1] = 0x80
			resp[3] = byte(len(sn))
			copy(resp[4:], sn)
			e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
			return
		case 0x83:
			idStr := fmt.Sprintf("GhostPort v1-LUN%d", lunNum)
			resp := make([]byte, 8+len(idStr))
			resp[0] = pdt
			resp[1] = 0x83
			binary.BigEndian.PutUint16(resp[2:4], uint16(4+len(idStr)))
			resp[4] = 0x02
			resp[5] = 0x01
			resp[7] = byte(len(idStr))
			copy(resp[8:], idStr)
			e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
			return
		default:
			if u != nil {
				u.setSense(0x05, 0x24, 0x00)
			}
			e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
			return
		}
	}

	if !evpd && !e.verbose && e.loggedInqGen != e.activeBulkGen {
		e.loggedInqGen = e.activeBulkGen
		log.Printf("[scsi] host INQUIRY lun=%d pdt=0x%02x alloc=%d", lunNum, pdt, alloc)
	}
	var resp [36]byte
	resp[0] = pdt
	resp[1] = 0x80 // RMB = Removable
	resp[2] = 0x04 // SPC-2 (maximum compatibility with ancient BIOSes like OptiPlex 390)
	resp[3] = 0x02 // Response data format 2
	resp[4] = 31   // Additional length
	copy(resp[8:16], "GhostPrt")
	if isOpt {
		copy(resp[16:32], "Virtual DVD-ROM ")
	} else {
		copy(resp[16:32], "Virtual USB Disk")
	}
	copy(resp[32:36], "0100")
	e.sendMetaReply(tag, dataLen, sliceCap(resp[:], alloc), cswStatusGood)
}

func (e *botEngine) handleReportLuns(tag, dataLen uint32) {
	count := len(e.luns)
	listBytes := uint32(count * 8)
	resp := make([]byte, 8+listBytes)
	binary.BigEndian.PutUint32(resp[0:4], listBytes)
	for i := 0; i < count; i++ {
		resp[8+i*8+1] = byte(i)
	}
	e.sendMetaReply(tag, dataLen, resp, cswStatusGood)
}

func (e *botEngine) handleReadBlocks(u *lunUnit, tag, dataLen uint32, lba, cnt uint64) {
	if cnt == 0 {
		e.sendCSW(tag, dataLen, cswStatusGood)
		return
	}
	numBlks := u.numBlks()
	if lba >= numBlks || cnt > numBlks || lba+cnt > numBlks {
		u.setSense(0x05, 0x21, 0x00)
		e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
		return
	}

	bs := uint64(u.blkSize())
	totalBytes := cnt * bs
	if uint64(dataLen) < totalBytes {
		totalBytes = uint64(dataLen)
	}

	fileOff := int64(lba * bs)
	var sent uint64
	for sent < totalBytes {
		chunk := totalBytes - sent
		if chunk > uint64(len(e.ioBuf)) {
			chunk = uint64(len(e.ioBuf))
		}
		buf := e.ioBuf[:chunk]
		n, err := u.backend.ReadAt(buf, fileOff+int64(sent))
		if err != nil {
			log.Printf("[scsi] read err off=%d len=%d: %v", fileOff+int64(sent), chunk, err)
			u.setSense(0x03, 0x11, 0x00)
			e.sendReplyRaw(tag, dataLen-uint32(sent), nil, cswStatusFailed)
			return
		}
		if err := e.tr.writeIn(buf[:n]); err != nil {
			if !e.tr.isStopping() && !errors.Is(err, syscall.ESHUTDOWN) {
				log.Printf("[scsi] bulk write err during READ: %v", err)
			}
			return
		}
		sent += uint64(n)
	}

	residue := dataLen - uint32(sent)
	if residue > 0 && (sent == 0 || sent%maxPacketFS == 0) {
		e.tr.haltIn()
	}
	e.sendCSW(tag, residue, cswStatusGood)
}

func (e *botEngine) handleWriteBlocks(u *lunUnit, tag, dataLen uint32, lba, cnt uint64) {
	if u.isRO() {
		_ = e.drainOut(dataLen)
		u.setSense(0x07, 0x27, 0x00)
		e.sendCSW(tag, dataLen, cswStatusFailed)
		return
	}
	if cnt == 0 {
		e.sendCSW(tag, dataLen, cswStatusGood)
		return
	}
	numBlks := u.numBlks()
	if lba >= numBlks || cnt > numBlks || lba+cnt > numBlks {
		_ = e.drainOut(dataLen)
		u.setSense(0x05, 0x21, 0x00)
		e.sendCSW(tag, dataLen, cswStatusFailed)
		return
	}
	bs := uint64(u.blkSize())
	totalBytes := cnt * bs
	if uint64(dataLen) < totalBytes {
		totalBytes = uint64(dataLen)
	}
	fileOff := int64(lba * bs)
	var recvd uint64
	for recvd < totalBytes {
		chunk := totalBytes - recvd
		if chunk > uint64(len(e.ioBuf)) {
			chunk = uint64(len(e.ioBuf))
		}
		buf := e.ioBuf[:chunk]
		if err := e.readExactOut(buf); err != nil {
			return
		}
		if _, err := u.backend.WriteAt(buf, fileOff+int64(recvd)); err != nil {
			u.setSense(0x03, 0x0C, 0x00)
			if totalBytes > recvd+chunk {
				_ = e.drainOut(uint32(totalBytes - recvd - chunk))
			}
			e.sendCSW(tag, dataLen-uint32(recvd), cswStatusFailed)
			return
		}
		recvd += chunk
	}
	e.sendCSW(tag, dataLen-uint32(recvd), cswStatusGood)
}

// buildModePage05 builds the exact 32-byte UFI/SCSI Flexible Disk Page (Page 0x05)
// required by Dell OptiPlex 390 Legacy16Rom (0x8cd6..0x8d41):
//   [0]=0x05, [1]=0x1E (30 bytes following -> 32B total; + 8B MODE SENSE(10) hdr = 40B = 0x28!)
//   [2:4]=Transfer Rate (5000 kbit/s)
//   [4]=Heads (read by Legacy16Rom @ 0x8d2d -> EBDA+0x104)
//   [5]=Sectors/Track (read by Legacy16Rom @ 0x8d33 -> EBDA+0x105)
//   [6:8]=Bytes/Sector (big-endian)
//   [8:10]=Cylinders (big-endian, read by Legacy16Rom @ 0x8d39 -> EBDA+0x108)
func buildModePage05(numBlocks uint64, blockSize uint32) []byte {
	var heads byte = 255
	var spt byte = 63
	total512 := (numBlocks * uint64(blockSize)) / 512
	if total512 <= 2880 {
		heads = 2
		spt = 18
	} else if total512 <= 1048576 {
		heads = 64
		spt = 32
	}
	cyls := total512 / (uint64(heads) * uint64(spt))
	if cyls == 0 {
		cyls = 1
	}
	if cyls > 65535 {
		cyls = 65535
	}

	p05 := make([]byte, 32)
	p05[0] = 0x05 // Page Code: Flexible Disk Page
	p05[1] = 0x1E // Page Length: 30 bytes (total 32 bytes)
	binary.BigEndian.PutUint16(p05[2:4], 5000)
	p05[4] = heads
	p05[5] = spt
	binary.BigEndian.PutUint16(p05[6:8], uint16(blockSize))
	binary.BigEndian.PutUint16(p05[8:10], uint16(cyls))
	binary.BigEndian.PutUint16(p05[28:30], 300) // Medium rotation rate (RPM)
	return p05
}

func (e *botEngine) handleModeSense(u *lunUnit, tag, dataLen uint32, cdb []byte, is10 bool) {
	pageCode := cdb[2] & 0x3F
	var alloc uint32
	if is10 {
		alloc = uint32(binary.BigEndian.Uint16(cdb[7:9]))
	} else {
		alloc = uint32(cdb[4])
	}
	if alloc == 0 || alloc > dataLen {
		alloc = dataLen
	}

	var pages []byte
	// Rule #4: ALWAYS honor Page 0x05 (Flexible Disk) with ZERO STALL for BOTH HDD & DVD!
	if pageCode == 0x05 {
		pages = append(pages, buildModePage05(u.numBlks(), u.blkSize())...)
	} else if u.isOptical() {
		if pageCode == 0x2A || pageCode == 0x3F {
			p2a := make([]byte, 28)
			p2a[0] = 0x2A
			p2a[1] = 26
			p2a[2] = 0x0B // Read CD-R, CD-RW, DVD-ROM
			p2a[4] = 0x71 // Multi-session, Mode 2 Form 1/2
			p2a[6] = 0x29 // Tray loading, eject, lock
			binary.BigEndian.PutUint16(p2a[8:10], 22160)
			binary.BigEndian.PutUint16(p2a[12:14], 2048)
			binary.BigEndian.PutUint16(p2a[14:16], 22160)
			pages = append(pages, p2a...)
		}
	} else {
		if pageCode == 0x08 || pageCode == 0x3F {
			p08 := make([]byte, 20)
			p08[0] = 0x08
			p08[1] = 18
			pages = append(pages, p08...)
		}
		if pageCode == 0x1C || pageCode == 0x3F {
			p1c := make([]byte, 12)
			p1c[0] = 0x1C // Informational Exceptions Control
			p1c[1] = 10
			pages = append(pages, p1c...)
		}
		if pageCode == 0x3F {
			pages = append(pages, buildModePage05(u.numBlks(), u.blkSize())...)
		}
	}

	var wp byte
	if u.isRO() {
		wp = 0x80
	}
	var mediumType byte
	if u.isOptical() {
		mediumType = 0x40 // DVD-ROM
	}

	var resp []byte
	if is10 {
		resp = make([]byte, 8+len(pages))
		binary.BigEndian.PutUint16(resp[0:2], uint16(6+len(pages)))
		resp[2] = mediumType
		resp[3] = wp
		copy(resp[8:], pages)
	} else {
		resp = make([]byte, 4+len(pages))
		resp[0] = byte(3 + len(pages))
		resp[1] = mediumType
		resp[2] = wp
		copy(resp[4:], pages)
	}
	e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
}

func lbaToMSF(lba uint64) (byte, byte, byte) {
	frames := lba + 150
	const maxFrames = 256*60*75 - 1
	if frames > maxFrames {
		frames = maxFrames
	}
	m := frames / (60 * 75)
	rem := frames % (60 * 75)
	s := rem / 75
	f := rem % 75
	return byte(m), byte(s), byte(f)
}

func (e *botEngine) handleReadTOC(u *lunUnit, tag, dataLen uint32, cdb []byte) {
	if !u.isOptical() {
		u.setSense(0x05, 0x20, 0x00)
		e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
		return
	}
	msf := (cdb[1] & 0x02) != 0
	format := cdb[2] & 0x0F
	if format == 0 && (cdb[9]&0xC0) != 0 {
		format = (cdb[9] >> 6) & 0x03
	}
	startTrack := cdb[6]
	alloc := uint32(binary.BigEndian.Uint16(cdb[7:9]))
	if alloc == 0 || alloc > dataLen {
		alloc = dataLen
	}

	leadOutLba := u.numBlks()
	if leadOutLba > 0xFFFFFFFF {
		leadOutLba = 0xFFFFFFFF
	}

	switch format {
	case 0:
		if startTrack > 1 && startTrack != 0xAA {
			u.setSense(0x05, 0x24, 0x00)
			e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
			return
		}
		var resp []byte
		if startTrack == 0xAA {
			resp = make([]byte, 12)
			binary.BigEndian.PutUint16(resp[0:2], 10)
			resp[2], resp[3] = 1, 1
			resp[5], resp[6] = 0x14, 0xAA
			if msf {
				m, s, f := lbaToMSF(leadOutLba)
				resp[9], resp[10], resp[11] = m, s, f
			} else {
				binary.BigEndian.PutUint32(resp[8:12], uint32(leadOutLba))
			}
		} else {
			resp = make([]byte, 20)
			binary.BigEndian.PutUint16(resp[0:2], 18)
			resp[2], resp[3] = 1, 1
			resp[5], resp[6] = 0x14, 1
			if msf {
				m, s, f := lbaToMSF(0)
				resp[9], resp[10], resp[11] = m, s, f
			}
			resp[13], resp[14] = 0x14, 0xAA
			if msf {
				m, s, f := lbaToMSF(leadOutLba)
				resp[17], resp[18], resp[19] = m, s, f
			} else {
				binary.BigEndian.PutUint32(resp[16:20], uint32(leadOutLba))
			}
		}
		e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)

	case 1:
		resp := make([]byte, 12)
		binary.BigEndian.PutUint16(resp[0:2], 10)
		resp[2], resp[3] = 1, 1
		resp[5], resp[6] = 0x14, 1
		if msf {
			m, s, f := lbaToMSF(0)
			resp[9], resp[10], resp[11] = m, s, f
		}
		e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)

	case 2:
		lm, ls, lf := lbaToMSF(leadOutLba)
		resp := make([]byte, 48)
		binary.BigEndian.PutUint16(resp[0:2], 46)
		resp[2], resp[3] = 1, 1
		copy(resp[4:15], []byte{1, 0x14, 0, 0xA0, 0, 0, 0, 0, 1, 0, 0})
		copy(resp[15:26], []byte{1, 0x14, 0, 0xA1, 0, 0, 0, 0, 1, 0, 0})
		copy(resp[26:37], []byte{1, 0x14, 0, 0xA2, 0, 0, 0, 0, lm, ls, lf})
		copy(resp[37:48], []byte{1, 0x14, 0, 0x01, 0, 0, 0, 0, 0, 2, 0})
		e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)

	default:
		u.setSense(0x05, 0x24, 0x00)
		e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
	}
}

func (e *botEngine) handleGetConfiguration(u *lunUnit, tag, dataLen uint32, cdb []byte) {
	if !u.isOptical() {
		u.setSense(0x05, 0x20, 0x00)
		e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
		return
	}
	rt := cdb[1] & 0x03
	startFeat := binary.BigEndian.Uint16(cdb[2:4])
	alloc := uint32(binary.BigEndian.Uint16(cdb[7:9]))
	if alloc == 0 || alloc > dataLen {
		alloc = dataLen
	}

	type feat struct {
		code    uint16
		current bool
		data    []byte
	}
	allFeats := []feat{
		{0x0000, true, []byte{0x00, 0x00, 0x03, 0x08, 0x00, 0x10, 0x01, 0x00, 0x00, 0x08, 0x00, 0x00}},
		{0x0001, true, []byte{0x00, 0x01, 0x0B, 0x08, 0x00, 0x00, 0x00, 0x07, 0x01, 0x00, 0x00, 0x00}},
		{0x0002, true, []byte{0x00, 0x02, 0x07, 0x04, 0x02, 0x00, 0x00, 0x00}},
		{0x0003, true, []byte{0x00, 0x03, 0x03, 0x04, 0x29, 0x00, 0x00, 0x00}},
		{0x0010, true, []byte{0x00, 0x10, 0x01, 0x08, 0x00, 0x00, 0x08, 0x00, 0x00, 0x10, 0x00, 0x00}},
		{0x001E, false, []byte{0x00, 0x1E, 0x00, 0x04, 0x00, 0x00, 0x00, 0x00}},
		{0x001F, true, []byte{0x00, 0x1F, 0x09, 0x04, 0x00, 0x00, 0x00, 0x00}},
	}

	var body []byte
	for _, f := range allFeats {
		if f.code < startFeat {
			continue
		}
		if rt == 1 && !f.current {
			continue
		}
		if rt == 2 && f.code != startFeat {
			continue
		}
		body = append(body, f.data...)
	}

	resp := make([]byte, 8+len(body))
	binary.BigEndian.PutUint32(resp[0:4], uint32(4+len(body)))
	binary.BigEndian.PutUint16(resp[6:8], 0x0010)
	copy(resp[8:], body)
	e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
}

func (e *botEngine) handleGetEventStatus(u *lunUnit, tag, dataLen uint32, cdb []byte) {
	if (cdb[1] & 0x01) == 0 {
		u.setSense(0x05, 0x24, 0x00)
		e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
		return
	}
	reqClass := cdb[4]
	alloc := uint32(binary.BigEndian.Uint16(cdb[7:9]))
	if alloc == 0 || alloc > dataLen {
		alloc = dataLen
	}
	if (reqClass & 0x10) != 0 {
		resp := []byte{0x00, 0x06, 0x04, 0x10, 0x00, 0x02, 0x00, 0x00}
		e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
		return
	}
	resp := []byte{0x00, 0x02, 0x80, 0x10}
	e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
}

func (e *botEngine) handleReadDiscInfo(u *lunUnit, tag, dataLen uint32, cdb []byte) {
	if !u.isOptical() {
		u.setSense(0x05, 0x20, 0x00)
		e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
		return
	}
	alloc := uint32(binary.BigEndian.Uint16(cdb[7:9]))
	if alloc == 0 || alloc > dataLen {
		alloc = dataLen
	}
	resp := make([]byte, 34)
	binary.BigEndian.PutUint16(resp[0:2], 32)
	resp[2] = 0x0E
	resp[3], resp[4], resp[5], resp[6] = 1, 1, 1, 1
	e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
}

func (e *botEngine) handleReadTrackInfo(u *lunUnit, tag, dataLen uint32, cdb []byte) {
	if !u.isOptical() {
		u.setSense(0x05, 0x20, 0x00)
		e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
		return
	}
	alloc := uint32(binary.BigEndian.Uint16(cdb[7:9]))
	if alloc == 0 || alloc > dataLen {
		alloc = dataLen
	}
	blocks := u.numBlks()
	if blocks > 0xFFFFFFFF {
		blocks = 0xFFFFFFFF
	}
	resp := make([]byte, 36)
	binary.BigEndian.PutUint16(resp[0:2], 34)
	resp[2], resp[3] = 1, 1
	resp[5], resp[6] = 0x04, 0x01
	binary.BigEndian.PutUint32(resp[24:28], uint32(blocks))
	e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
}

func (e *botEngine) handleReadDvdStructure(u *lunUnit, tag, dataLen uint32, cdb []byte) {
	if !u.isOptical() {
		u.setSense(0x05, 0x20, 0x00)
		e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
		return
	}
	format := cdb[7]
	alloc := uint32(binary.BigEndian.Uint16(cdb[8:10]))
	if alloc == 0 || alloc > dataLen {
		alloc = dataLen
	}

	switch format {
	case 0x00:
		resp := make([]byte, 4+2048)
		binary.BigEndian.PutUint16(resp[0:2], 2050)
		body := resp[4:]
		body[0] = 0x01
		body[1] = 0x02
		const singleLayerMax = 2295104
		const startPSN uint32 = 0x030000
		endPSN := uint64(startPSN) + u.numBlks() - 1
		if endPSN > 0x00FFFFFF {
			endPSN = 0x00FFFFFF
		}
		if u.numBlks() > singleLayerMax {
			body[2] = 0x21
			binary.BigEndian.PutUint32(body[4:8], startPSN)
			binary.BigEndian.PutUint32(body[8:12], uint32(endPSN))
			binary.BigEndian.PutUint32(body[12:16], startPSN+singleLayerMax-1)
		} else {
			body[2] = 0x01
			binary.BigEndian.PutUint32(body[4:8], startPSN)
			binary.BigEndian.PutUint32(body[8:12], uint32(endPSN))
		}
		e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
	case 0x01:
		resp := []byte{0x00, 0x06, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
		e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
	case 0xFF:
		resp := []byte{0x00, 0x0A, 0x00, 0x00, 0x00, 0x40, 0x08, 0x04, 0x01, 0x40, 0x00, 0x08}
		e.sendMetaReply(tag, dataLen, sliceCap(resp, alloc), cswStatusGood)
	default:
		u.setSense(0x05, 0x24, 0x00)
		e.sendReplyRaw(tag, dataLen, nil, cswStatusFailed)
	}
}

func sliceCap(b []byte, max uint32) []byte {
	if uint32(len(b)) > max {
		return b[:max]
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
