package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ==================== CDC-NCM 1.0 Constants ====================

const (
	ncmNth16Sig = 0x484D434E // "NCMH"
	ncmNdp16Sig = 0x304D434E // "NCM0"

	ncmMaxNtbSize    = 16384
	ncmMaxDatagrams  = 16
	ncmDivisor       = 4
	ncmPayloadRemain = 0
	ncmNdpAlignment  = 4

	cdcReqSetEthPktFilter = 0x43
	ncmReqGetNtbParams    = 0x80
	ncmReqGetNetAddress   = 0x81
	ncmReqSetNetAddress   = 0x82
	ncmReqGetNtbFormat    = 0x83
	ncmReqSetNtbFormat    = 0x84
	ncmReqGetNtbInputSize = 0x85
	ncmReqSetNtbInputSize = 0x86
)

// ==================== FunctionFS v2 CDC-NCM 1.0 Descriptors ====================

// buildNcmFfsDescriptors builds standard USB CDC-NCM 1.0 descriptors with
// Control IF0, Data IF1 Alt0 (0 EPs per NCM spec) & Alt1 (Bulk IN/OUT), plus
// MS OS Compatible ID "WINNCM" so Windows 10/11, macOS & Linux bind natively.
func buildNcmFfsDescriptors() []byte {
	iad := []byte{8, 0x0B, 0, 2, 0x02, 0x0D, 0x00, 1}
	ctrlIntf := []byte{9, 0x04, 0, 0, 1, 0x02, 0x0D, 0x00, 2}
	// Data Interface Alt 0 (0 endpoints) and Alt 1 (2 Bulk endpoints)
	dataIntfAlt0 := []byte{9, 0x04, 1, 0, 0, 0x0A, 0x00, 0x01, 3}
	dataIntfAlt1 := []byte{9, 0x04, 1, 1, 2, 0x0A, 0x00, 0x01, 3}

	fsNotify := []byte{7, 0x05, 0x81, 0x03, 16, 0, 16}
	fsIn := []byte{7, 0x05, 0x82, 0x02, 64, 0, 0}
	fsOut := []byte{7, 0x05, 0x03, 0x02, 64, 0, 0}

	hsNotify := []byte{7, 0x05, 0x81, 0x03, 16, 0, 9}
	hsIn := []byte{7, 0x05, 0x82, 0x02, 0x00, 0x02, 0}
	hsOut := []byte{7, 0x05, 0x03, 0x02, 0x00, 0x02, 0}

	ssNotify := []byte{7, 0x05, 0x81, 0x03, 16, 0, 9}
	ssNotifyComp := []byte{6, 0x30, 0, 0, 16, 0}
	ssIn := []byte{7, 0x05, 0x82, 0x02, 0x00, 0x04, 0}
	ssBulkComp := []byte{6, 0x30, 15, 0, 0, 0} // bMaxBurst=15 (16 KiB SuperSpeed bursts)
	ssOut := []byte{7, 0x05, 0x03, 0x02, 0x00, 0x04, 0}

	buildSpeedBlock := func(notify, notifyComp, inEp, inComp, outEp, outComp []byte) ([]byte, uint32) {
		var b bytes.Buffer
		var cnt uint32
		write := func(d []byte) {
			if len(d) > 0 {
				b.Write(d)
				cnt++
			}
		}
		write(iad)
		write(ctrlIntf)
		write(notify)
		write(notifyComp)
		write(dataIntfAlt0)
		write(dataIntfAlt1)
		write(inEp)
		write(inComp)
		write(outEp)
		write(outComp)
		return b.Bytes(), cnt
	}

	fsBody, fsCount := buildSpeedBlock(fsNotify, nil, fsIn, nil, fsOut, nil)
	hsBody, hsCount := buildSpeedBlock(hsNotify, nil, hsIn, nil, hsOut, nil)
	ssBody, ssCount := buildSpeedBlock(ssNotify, ssNotifyComp, ssIn, ssBulkComp, ssOut, ssBulkComp)
	osBody := buildFfsMSOSCompatDesc(0, "WINNCM", "")

	totalLen := uint32(28 + len(fsBody) + len(hsBody) + len(ssBody) + len(osBody))
	buf := make([]byte, 28, totalLen)
	binary.LittleEndian.PutUint32(buf[0:4], ffsDescriptorsMagicV2)
	binary.LittleEndian.PutUint32(buf[4:8], totalLen)
	binary.LittleEndian.PutUint32(buf[8:12], ffsHasFSDesc|ffsHasHSDesc|ffsHasSSDesc|ffsHasMSOSDesc)
	binary.LittleEndian.PutUint32(buf[12:16], fsCount)
	binary.LittleEndian.PutUint32(buf[16:20], hsCount)
	binary.LittleEndian.PutUint32(buf[20:24], ssCount)
	binary.LittleEndian.PutUint32(buf[24:28], 1)
	buf = append(buf, fsBody...)
	buf = append(buf, hsBody...)
	buf = append(buf, ssBody...)
	buf = append(buf, osBody...)
	return buf
}

func buildNcmFfsStrings() []byte {
	// String index 4 is the 12-hex-digit MAC address referenced by cdcEther.iMACAddress
	return buildFfsStringsList("GhostPort NCM", "GhostPort NCM Control", "GhostPort NCM Data", "0247504E4302")
}

// ==================== CDC-NCM NTB16 Framing ====================

func buildNcmNtbParameters() []byte {
	// 28-byte USB CDC NCM NTB Parameter Structure (Table 6-3)
	b := make([]byte, 28)
	binary.LittleEndian.PutUint16(b[0:2], 28)               // wLength
	binary.LittleEndian.PutUint16(b[2:4], 0x0001)           // bmNtbFormatsSupported (NTB-16)
	binary.LittleEndian.PutUint32(b[4:8], ncmMaxNtbSize)    // dwNtbInMaxSize
	binary.LittleEndian.PutUint16(b[8:10], ncmDivisor)      // wNdpInDivisor
	binary.LittleEndian.PutUint16(b[10:12], ncmPayloadRemain)
	binary.LittleEndian.PutUint16(b[12:14], ncmNdpAlignment)
	binary.LittleEndian.PutUint16(b[14:16], 0)              // reserved
	binary.LittleEndian.PutUint32(b[16:20], ncmMaxNtbSize)  // dwNtbOutMaxSize
	binary.LittleEndian.PutUint16(b[20:22], ncmDivisor)     // wNdpOutDivisor
	binary.LittleEndian.PutUint16(b[22:24], ncmPayloadRemain)
	binary.LittleEndian.PutUint16(b[24:26], ncmNdpAlignment)
	binary.LittleEndian.PutUint16(b[26:28], ncmMaxDatagrams)
	return b
}

// encodeNcmNtb16 packs one or more Ethernet frames into a standard NTH16 + NDP16
// transfer block ready for USB Bulk IN transmission.
func encodeNcmNtb16(seq uint16, frames [][]byte) []byte {
	if len(frames) == 0 {
		return nil
	}
	// Layout: [NTH16: 12B] [NDP16: 8B + (N+1)*4B] [aligned Ethernet frames...]
	ndpOffset := uint16(12)
	ndpLen := uint16(8 + (len(frames)+1)*4)
	// Align first datagram offset to 4 bytes
	dataStart := (int(ndpOffset) + int(ndpLen) + 3) &^ 3

	totalSize := dataStart
	offsets := make([]uint16, len(frames))
	for i, f := range frames {
		offsets[i] = uint16(totalSize)
		totalSize = (totalSize + len(f) + 3) &^ 3
	}

	buf := make([]byte, totalSize)
	// NTH16 (12 bytes)
	binary.LittleEndian.PutUint32(buf[0:4], ncmNth16Sig)
	binary.LittleEndian.PutUint16(buf[4:6], 12)
	binary.LittleEndian.PutUint16(buf[6:8], seq)
	binary.LittleEndian.PutUint16(buf[8:10], uint16(totalSize))
	binary.LittleEndian.PutUint16(buf[10:12], ndpOffset)

	// NDP16
	binary.LittleEndian.PutUint32(buf[ndpOffset:ndpOffset+4], ncmNdp16Sig)
	binary.LittleEndian.PutUint16(buf[ndpOffset+4:ndpOffset+6], ndpLen)
	binary.LittleEndian.PutUint16(buf[ndpOffset+6:ndpOffset+8], 0) // wNextNdpIndex = 0
	for i, f := range frames {
		entryOff := int(ndpOffset) + 8 + i*4
		binary.LittleEndian.PutUint16(buf[entryOff:entryOff+2], offsets[i])
		binary.LittleEndian.PutUint16(buf[entryOff+2:entryOff+4], uint16(len(f)))
		copy(buf[offsets[i]:], f)
	}
	return buf
}

// decodeNcmNtb16 extracts all Ethernet frames from a host-sent NTH16/NDP16 block.
func decodeNcmNtb16(buf []byte) [][]byte {
	if len(buf) < 12 || binary.LittleEndian.Uint32(buf[0:4]) != ncmNth16Sig {
		return nil
	}
	blockLen := int(binary.LittleEndian.Uint16(buf[8:10]))
	if blockLen > 0 && blockLen < len(buf) {
		buf = buf[:blockLen]
	}
	ndpIdx := int(binary.LittleEndian.Uint16(buf[10:12]))

	var frames [][]byte
	visited := 0
	for ndpIdx >= 12 && ndpIdx+8 <= len(buf) && visited < 16 {
		visited++
		sig := binary.LittleEndian.Uint32(buf[ndpIdx : ndpIdx+4])
		if sig != ncmNdp16Sig && sig != 0x314D434E { // NCM0 or NCM1
			break
		}
		ndpLen := int(binary.LittleEndian.Uint16(buf[ndpIdx+4 : ndpIdx+6]))
		nextNdp := int(binary.LittleEndian.Uint16(buf[ndpIdx+6 : ndpIdx+8]))
		if ndpLen < 12 || ndpIdx+ndpLen > len(buf) {
			break
		}
		for pos := ndpIdx + 8; pos+4 <= ndpIdx+ndpLen; pos += 4 {
			dgIdx := int(binary.LittleEndian.Uint16(buf[pos : pos+2]))
			dgLen := int(binary.LittleEndian.Uint16(buf[pos+2 : pos+4]))
			if dgIdx == 0 && dgLen == 0 {
				break
			}
			if dgIdx >= 12 && dgLen > 0 && dgIdx+dgLen <= len(buf) {
				f := make([]byte, dgLen)
				copy(f, buf[dgIdx:dgIdx+dgLen])
				frames = append(frames, f)
			}
		}
		ndpIdx = nextNdp
	}
	return frames
}

// ==================== FunctionFS NCM Bridge Runtime ====================

type ncmFfsBridge struct {
	ffsDir      string
	ep0Fd       int
	netDev      l2FastDev
	verbose     bool
	onUSBActive func(active bool, reason string)

	stopping     atomic.Bool
	ntbInputSize atomic.Uint32
	txSeq        atomic.Uint32
	stateMu      sync.Mutex
	enabled      bool
	ep1Fd        int
	ep2Fd        int
	ep3Fd        int

	rxTid atomic.Int32
	txTid atomic.Int32
}

func (b *ncmFfsBridge) setUSBActive(active bool, reason string) {
	if b.onUSBActive != nil {
		b.onUSBActive(active, reason)
	}
}

func startNcmFfsBridge(ffsDir string, netDev l2FastDev, verbose bool, onUSBActive func(bool, string)) (func(), error) {
	ep0Path := filepath.Join(ffsDir, "ep0")
	ep0Fd, err := syscall.Open(ep0Path, syscall.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", ep0Path, err)
	}
	descs := buildNcmFfsDescriptors()
	if err := writeAll(ep0Fd, descs); err != nil {
		_ = syscall.Close(ep0Fd)
		return nil, fmt.Errorf("write NCM FunctionFS descriptors (%d bytes): %w", len(descs), err)
	}
	strs := buildNcmFfsStrings()
	if err := writeAll(ep0Fd, strs); err != nil {
		_ = syscall.Close(ep0Fd)
		return nil, fmt.Errorf("write NCM FunctionFS strings: %w", err)
	}
	if err := setEp0NonBlock(ep0Fd); err != nil {
		_ = syscall.Close(ep0Fd)
		return nil, fmt.Errorf("set O_NONBLOCK on %s: %w", ep0Path, err)
	}

	b := &ncmFfsBridge{
		ffsDir:      ffsDir,
		ep0Fd:       ep0Fd,
		netDev:      netDev,
		verbose:     verbose,
		onUSBActive: onUSBActive,
		ep1Fd:       -1,
		ep2Fd:       -1,
		ep3Fd:       -1,
	}
	b.ntbInputSize.Store(ncmMaxNtbSize)

	go b.runEp0Loop()
	go b.runBulkInLoop()
	go b.runBulkOutLoop()

	return func() {
		b.stopping.Store(true)
		b.deactivateEndpoints()
		_ = syscall.Close(b.ep0Fd)
	}, nil
}

func (b *ncmFfsBridge) activateEndpoints() {
	b.stateMu.Lock()
	if !b.stopping.Load() {
		if b.ep1Fd < 0 {
			if fd, err := syscall.Open(filepath.Join(b.ffsDir, "ep1"), syscall.O_WRONLY, 0); err == nil {
				b.ep1Fd = fd
			}
		}
		if b.ep2Fd < 0 {
			if fd, err := syscall.Open(filepath.Join(b.ffsDir, "ep2"), syscall.O_WRONLY, 0); err == nil {
				b.ep2Fd = fd
			}
		}
		if b.ep3Fd < 0 {
			if fd, err := syscall.Open(filepath.Join(b.ffsDir, "ep3"), syscall.O_RDONLY, 0); err == nil {
				b.ep3Fd = fd
			}
		}
		b.enabled = b.ep1Fd >= 0 && b.ep2Fd >= 0 && b.ep3Fd >= 0
	}
	ep1 := b.ep1Fd
	b.stateMu.Unlock()

	// Notify host of link speed & connected state on Interrupt IN
	if ep1 >= 0 {
		go func(fd int) {
			// CONNECTION_SPEED_CHANGE (0x2A): 1 Gbps down / 1 Gbps up
			spd := []byte{
				0xA1, 0x2A, 0x00, 0x00, 0x00, 0x00, 0x08, 0x00,
				0x00, 0xCA, 0x9A, 0x3B, 0x00, 0xCA, 0x9A, 0x3B,
			}
			// NETWORK_CONNECTION (0x00): wValue=1 (Connected)
			conn := []byte{0xA1, 0x00, 0x01, 0x00, 0x00, 0x00, 0x00, 0x00}
			_, _ = rawBulkWrite(fd, spd)
			_, _ = rawBulkWrite(fd, conn)
		}(ep1)
	}
}

func (b *ncmFfsBridge) deactivateEndpoints() {
	b.stateMu.Lock()
	b.enabled = false
	ep1, ep2, ep3 := b.ep1Fd, b.ep2Fd, b.ep3Fd
	b.ep1Fd, b.ep2Fd, b.ep3Fd = -1, -1, -1
	b.stateMu.Unlock()

	kickThread(int(b.rxTid.Load()))
	kickThread(int(b.txTid.Load()))
	if ep1 >= 0 {
		_ = syscall.Close(ep1)
	}
	if ep2 >= 0 {
		_ = syscall.Close(ep2)
	}
	if ep3 >= 0 {
		_ = syscall.Close(ep3)
	}
}

func (b *ncmFfsBridge) runEp0Loop() {
	defer b.setUSBActive(false, "ncm_ep0_exit")
	var ev [12]byte
	for !b.stopping.Load() {
		n, err := readEp0Event(b.ep0Fd, ev[:], &b.stopping)
		if err != nil {
			if b.stopping.Load() {
				return
			}
			if errors.Is(err, syscall.EAGAIN) {
				continue
			}
			log.Printf("[ncm-ep0] read error: %v", err)
			return
		}
		if n < 12 {
			continue
		}
		switch ev[8] {
		case ffsEventBind:
			log.Printf("[ncm-ep0] FUNCTIONFS_BIND")
		case ffsEventUnbind:
			log.Printf("[ncm-ep0] FUNCTIONFS_UNBIND")
			b.setUSBActive(false, "FUNCTIONFS_UNBIND")
			b.deactivateEndpoints()
		case ffsEventEnable:
			log.Printf("[ncm-ep0] FUNCTIONFS_ENABLE")
			b.setUSBActive(true, "FUNCTIONFS_ENABLE")
			b.activateEndpoints()
		case ffsEventDisable:
			log.Printf("[ncm-ep0] FUNCTIONFS_DISABLE")
			b.setUSBActive(false, "FUNCTIONFS_DISABLE")
			b.deactivateEndpoints()
		case ffsEventSuspend:
			if b.verbose {
				log.Printf("[ncm-ep0] FUNCTIONFS_SUSPEND")
			}
			b.setUSBActive(false, "FUNCTIONFS_SUSPEND")
		case ffsEventResume:
			if b.verbose {
				log.Printf("[ncm-ep0] FUNCTIONFS_RESUME")
			}
			b.setUSBActive(true, "FUNCTIONFS_RESUME")
		case ffsEventSetup:
			reqType, req, _, _, wLength := parseFfsSetupEvent(ev[:])
			b.handleSetup(reqType, req, wLength)
		}
	}
}

func (b *ncmFfsBridge) handleSetup(reqType, req byte, wLength uint16) {
	switch {
	case reqType == 0xA1 && req == ncmReqGetNtbParams:
		resp := buildNcmNtbParameters()
		if int(wLength) < len(resp) {
			resp = resp[:wLength]
		}
		_, _ = ep0SetupWrite(b.ep0Fd, resp)
	case reqType == 0xA1 && req == ncmReqGetNetAddress:
		mac := []byte{0x02, 0x47, 0x50, 0x4E, 0x43, 0x02}
		if int(wLength) < len(mac) {
			mac = mac[:wLength]
		}
		_, _ = ep0SetupWrite(b.ep0Fd, mac)
	case reqType == 0xA1 && req == ncmReqGetNtbFormat:
		_, _ = ep0SetupWrite(b.ep0Fd, []byte{0x00, 0x00}) // NTB-16
	case reqType == 0xA1 && req == ncmReqGetNtbInputSize:
		var out [4]byte
		binary.LittleEndian.PutUint32(out[:], b.ntbInputSize.Load())
		_, _ = ep0SetupWrite(b.ep0Fd, out[:])
	case reqType == 0x21 && req == ncmReqSetNtbInputSize:
		buf := make([]byte, wLength)
		if wLength >= 4 {
			if n, err := ep0SetupRead(b.ep0Fd, buf); err == nil && n >= 4 {
				sz := binary.LittleEndian.Uint32(buf[0:4])
				if sz >= 2048 && sz <= ncmMaxNtbSize {
					b.ntbInputSize.Store(sz)
				}
			}
		} else {
			_, _ = ep0SetupRead(b.ep0Fd, nil)
		}
	case reqType == 0x21 && (req == ncmReqSetNtbFormat || req == cdcReqSetEthPktFilter || req == ncmReqSetNetAddress):
		if wLength > 0 {
			buf := make([]byte, wLength)
			_, _ = ep0SetupRead(b.ep0Fd, buf)
		} else {
			_, _ = ep0SetupRead(b.ep0Fd, nil)
		}
	default:
		stallEp0(b.ep0Fd, reqType)
	}
}

func (b *ncmFfsBridge) runBulkInLoop() {
	for !b.stopping.Load() {
		b.stateMu.Lock()
		ep2 := b.ep2Fd
		en := b.enabled
		b.stateMu.Unlock()
		if !en || ep2 < 0 {
			time.Sleep(25 * time.Millisecond)
			continue
		}

		aio, err := newFfsAioRing(ep2, true, rndisAioDepth, ncmMaxNtbSize+4096)
		if err != nil {
			b.runBulkInSync(ep2)
			continue
		}
		b.runBulkInAio(ep2, aio)
		aio.Close()
	}
}

func (b *ncmFfsBridge) runBulkInAio(ep2 int, aio *ffsAioRing) {
	batch := make([][]byte, 0, ncmMaxDatagrams)
	scratch := make([]byte, ncmMaxNtbSize)
	idxArr := make([]int, 1)
	lenArr := make([]int, 1)

	for !b.stopping.Load() {
		b.stateMu.Lock()
		stillSame := b.enabled && b.ep2Fd == ep2
		b.stateMu.Unlock()
		if !stillSame {
			return
		}
		if aio.Inflight() > 0 {
			if evts, rerr := aio.Reap(0, 0); rerr == nil {
				for _, ev := range evts {
					aio.PushFreeSlot(int(ev.Data))
				}
			}
		}
		if aio.FreeCount() == 0 {
			evts, rerr := aio.Reap(1, 50*time.Millisecond)
			if rerr != nil {
				return
			}
			for _, ev := range evts {
				aio.PushFreeSlot(int(ev.Data))
			}
			if aio.FreeCount() == 0 {
				continue
			}
		}

		slotIdx, slotBuf, ok := aio.PopFreeSlot()
		if !ok {
			continue
		}
		maxSz := int(b.ntbInputSize.Load())
		batch = batch[:0]
		sOff := 0
		est := 24
		_, _ = b.netDev.ReadBatch(30, func(frame []byte) bool {
			if len(batch) >= ncmMaxDatagrams || est+len(frame)+8 > maxSz || sOff+len(frame) > len(scratch) {
				return len(batch) == 0
			}
			copy(scratch[sOff:sOff+len(frame)], frame)
			batch = append(batch, scratch[sOff:sOff+len(frame)])
			sOff += len(frame)
			est += len(frame) + 8
			return true
		})
		if len(batch) == 0 {
			aio.PushFreeSlot(slotIdx)
			continue
		}
		ntb := encodeNcmNtb16(uint16(b.txSeq.Add(1)), batch)
		if len(ntb) > len(slotBuf) {
			aio.PushFreeSlot(slotIdx)
			continue
		}
		copy(slotBuf, ntb)
		idxArr[0] = slotIdx
		lenArr[0] = len(ntb)
		if _, serr := aio.SubmitBatch(idxArr, lenArr); serr != nil {
			aio.PushFreeSlot(slotIdx)
			return
		}
	}
}

func (b *ncmFfsBridge) runBulkInSync(ep2 int) {
	batch := make([][]byte, 0, ncmMaxDatagrams)
	scratch := make([]byte, ncmMaxNtbSize)
	for !b.stopping.Load() {
		b.stateMu.Lock()
		stillSame := b.enabled && b.ep2Fd == ep2
		b.stateMu.Unlock()
		if !stillSame {
			return
		}
		maxSz := int(b.ntbInputSize.Load())
		batch = batch[:0]
		sOff := 0
		est := 24
		_, _ = b.netDev.ReadBatch(30, func(frame []byte) bool {
			if len(batch) >= ncmMaxDatagrams || est+len(frame)+8 > maxSz || sOff+len(frame) > len(scratch) {
				return len(batch) == 0
			}
			copy(scratch[sOff:sOff+len(frame)], frame)
			batch = append(batch, scratch[sOff:sOff+len(frame)])
			sOff += len(frame)
			est += len(frame) + 8
			return true
		})
		if len(batch) == 0 {
			continue
		}
		ntb := encodeNcmNtb16(uint16(b.txSeq.Add(1)), batch)
		if err := writeBulkAllTracked(ep2, ntb, &b.txTid); err != nil {
			return
		}
	}
}

func (b *ncmFfsBridge) runBulkOutLoop() {
	for !b.stopping.Load() {
		b.stateMu.Lock()
		ep3 := b.ep3Fd
		en := b.enabled
		b.stateMu.Unlock()
		if !en || ep3 < 0 {
			time.Sleep(25 * time.Millisecond)
			continue
		}

		aio, err := newFfsAioRing(ep3, false, rndisAioDepth, ncmMaxNtbSize+4096)
		if err != nil {
			b.runBulkOutSync(ep3)
			continue
		}
		b.runBulkOutAio(ep3, aio)
		aio.Close()
	}
}

func (b *ncmFfsBridge) runBulkOutAio(ep3 int, aio *ffsAioRing) {
	allIdx := make([]int, rndisAioDepth)
	allLen := make([]int, rndisAioDepth)
	for i := 0; i < rndisAioDepth; i++ {
		idx, _, _ := aio.PopFreeSlot()
		allIdx[i] = idx
		allLen[i] = ncmMaxNtbSize
	}
	if _, err := aio.SubmitBatch(allIdx, allLen); err != nil {
		return
	}
	resubIdx := make([]int, 0, rndisAioDepth)
	resubLen := make([]int, 0, rndisAioDepth)
	for !b.stopping.Load() {
		b.stateMu.Lock()
		stillSame := b.enabled && b.ep3Fd == ep3
		b.stateMu.Unlock()
		if !stillSame {
			return
		}
		evts, err := aio.Reap(1, 80*time.Millisecond)
		if err != nil {
			return
		}
		resubIdx = resubIdx[:0]
		resubLen = resubLen[:0]
		fatal := false
		for _, ev := range evts {
			idx := int(ev.Data)
			if ev.Res < 0 {
				if ev.Res == -int64(syscall.ESHUTDOWN) || ev.Res == -int64(syscall.ENODEV) || ev.Res == -int64(syscall.EBADF) {
					fatal = true
				}
			} else if ev.Res >= 12 {
				frames := decodeNcmNtb16(aio.SlotBuf(idx)[:int(ev.Res)])
				if len(frames) > 0 {
					_, _ = b.netDev.WriteBatch(frames)
				}
			}
			resubIdx = append(resubIdx, idx)
			resubLen = append(resubLen, ncmMaxNtbSize)
		}
		if fatal || b.stopping.Load() {
			return
		}
		if len(resubIdx) > 0 {
			if _, serr := aio.SubmitBatch(resubIdx, resubLen); serr != nil {
				return
			}
		}
	}
}

func (b *ncmFfsBridge) runBulkOutSync(ep3 int) {
	buf := make([]byte, ncmMaxNtbSize)
	for !b.stopping.Load() {
		b.stateMu.Lock()
		stillSame := b.enabled && b.ep3Fd == ep3
		b.stateMu.Unlock()
		if !stillSame {
			return
		}
		n, err := rawBulkReadTracked(ep3, buf, &b.rxTid)
		if err != nil {
			return
		}
		frames := decodeNcmNtb16(buf[:n])
		if len(frames) > 0 {
			_, _ = b.netDev.WriteBatch(frames)
		}
	}
}
