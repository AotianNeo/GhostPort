package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ==================== RNDIS 1.0 Protocol Constants ====================

const (
	ffsHasMSOSDesc = 8

	// RNDIS Control & Data Message Types
	rndisMsgPacket     = 0x00000001
	rndisMsgInit       = 0x00000002
	rndisMsgInitC      = 0x80000002
	rndisMsgHalt       = 0x00000003
	rndisMsgQuery      = 0x00000004
	rndisMsgQueryC     = 0x80000004
	rndisMsgSet        = 0x00000005
	rndisMsgSetC       = 0x80000005
	rndisMsgReset      = 0x00000006
	rndisMsgResetC     = 0x80000006
	rndisMsgKeepAlive  = 0x00000008
	rndisMsgKeepAliveC = 0x80000008

	// RNDIS Status Codes
	rndisStatusSuccess      = 0x00000000
	rndisStatusFailure      = 0xC0000001
	rndisStatusNotSupported = 0xC00000BB

	// Standard NDIS OIDs queried by Windows usb8023.sys/rndismp6.sys & Linux rndis_host
	oidGenSupportedList       = 0x00010101
	oidGenHardwareStatus      = 0x00010102
	oidGenMediaSupported      = 0x00010103
	oidGenMediaInUse          = 0x00010104
	oidGenMaximumFrameSize    = 0x00010106
	oidGenLinkSpeed           = 0x00010107
	oidGenTransmitBlockSize   = 0x0001010A
	oidGenReceiveBlockSize    = 0x0001010B
	oidGenVendorID            = 0x0001010C
	oidGenVendorDescription   = 0x0001010D
	oidGenCurrentPacketFilter = 0x0001010E
	oidGenMaximumTotalSize    = 0x00010111
	oidGenMediaConnectStatus  = 0x00010114
	oidGenPhysicalMedium      = 0x00010202
	oidGenXmitOK              = 0x00020101
	oidGenRcvOK               = 0x00020102
	oidGenXmitError           = 0x00020103
	oidGenRcvError            = 0x00020104
	oidGenRcvNoBuffer         = 0x00020105
	oid8023PermanentAddress   = 0x01010101
	oid8023CurrentAddress     = 0x01010102
	oid8023MulticastList      = 0x01010103
	oid8023MaximumListSize    = 0x01010104
	oid8023RcvErrorAlignment  = 0x01020101
	oid8023XmitOneCollision   = 0x01020102
	oid8023XmitMoreCollisions = 0x01020103

	rndisPacketHeaderSize = 44
	rndisMaxTransferSize  = 32768
	rndisMaxPktsPerXfer   = 20
	rndisAioDepth         = 16
	rndisAioSlotSize      = 36864 // 36 KiB page-aligned (>32 KiB + ZLP pad headroom)
	rndisMTU              = 1500
	rndisMaxEthFrame      = 1514

	usbReqSendEncapCmd  = 0x00
	usbReqGetEncapResp  = 0x01
)

var rndisSupportedOIDs = []uint32{
	oidGenSupportedList,
	oidGenHardwareStatus,
	oidGenMediaSupported,
	oidGenMediaInUse,
	oidGenMaximumFrameSize,
	oidGenLinkSpeed,
	oidGenTransmitBlockSize,
	oidGenReceiveBlockSize,
	oidGenVendorID,
	oidGenVendorDescription,
	oidGenCurrentPacketFilter,
	oidGenMaximumTotalSize,
	oidGenMediaConnectStatus,
	oidGenPhysicalMedium,
	oidGenXmitOK,
	oidGenRcvOK,
	oidGenXmitError,
	oidGenRcvError,
	oidGenRcvNoBuffer,
	oid8023PermanentAddress,
	oid8023CurrentAddress,
	oid8023MulticastList,
	oid8023MaximumListSize,
	oid8023RcvErrorAlignment,
	oid8023XmitOneCollision,
	oid8023XmitMoreCollisions,
}

// ==================== FunctionFS v2 RNDIS 1.0 Descriptors ====================

// buildRndisFfsDescriptors builds standard Microsoft RNDIS 1.0 USB descriptors
// accepted by Linux f_fs.c (which rejects 0x24 CDC CS_INTERFACE descriptors):
// IAD (0xE0/0x01/0x03) + Control IF0 (Interrupt IN) + Data IF1 (Bulk IN/OUT)
// + MS OS Extended Compat ID "RNDIS"/"5162001".
func buildRndisFfsDescriptors() []byte {
	// Interface Association Descriptor: Wireless Controller / RF / RNDIS
	iad := []byte{8, 0x0B, 0, 2, 0xE0, 0x01, 0x03, 1}
	ctrlIntf := []byte{9, 0x04, 0, 0, 1, 0xE0, 0x01, 0x03, 2}
	dataIntf := []byte{9, 0x04, 1, 0, 2, 0x0A, 0x00, 0x00, 3}

	// FS endpoints
	fsNotify := []byte{7, 0x05, 0x81, 0x03, 8, 0, 1}
	fsIn := []byte{7, 0x05, 0x82, 0x02, 64, 0, 0}
	fsOut := []byte{7, 0x05, 0x03, 0x02, 64, 0, 0}

	// HS endpoints (bInterval=9 => 32ms polling for interrupt notify; 512B bulk)
	hsNotify := []byte{7, 0x05, 0x81, 0x03, 8, 0, 9}
	hsIn := []byte{7, 0x05, 0x82, 0x02, 0x00, 0x02, 0}
	hsOut := []byte{7, 0x05, 0x03, 0x02, 0x00, 0x02, 0}

	// SS endpoints + SuperSpeed Endpoint Companions
	ssNotify := []byte{7, 0x05, 0x81, 0x03, 8, 0, 9}
	ssNotifyComp := []byte{6, 0x30, 0, 0, 8, 0}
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
		write(dataIntf)
		write(inEp)
		write(inComp)
		write(outEp)
		write(outComp)
		return b.Bytes(), cnt
	}

	fsBody, fsCount := buildSpeedBlock(fsNotify, nil, fsIn, nil, fsOut, nil)
	hsBody, hsCount := buildSpeedBlock(hsNotify, nil, hsIn, nil, hsOut, nil)
	ssBody, ssCount := buildSpeedBlock(ssNotify, ssNotifyComp, ssIn, ssBulkComp, ssOut, ssBulkComp)
	osBody := buildFfsMSOSCompatDesc(0, "RNDIS", "5162001")

	totalLen := uint32(28 + len(fsBody) + len(hsBody) + len(ssBody) + len(osBody))
	buf := make([]byte, 28, totalLen)
	binary.LittleEndian.PutUint32(buf[0:4], ffsDescriptorsMagicV2)
	binary.LittleEndian.PutUint32(buf[4:8], totalLen)
	binary.LittleEndian.PutUint32(buf[8:12], ffsHasFSDesc|ffsHasHSDesc|ffsHasSSDesc|ffsHasMSOSDesc)
	binary.LittleEndian.PutUint32(buf[12:16], fsCount)
	binary.LittleEndian.PutUint32(buf[16:20], hsCount)
	binary.LittleEndian.PutUint32(buf[20:24], ssCount)
	binary.LittleEndian.PutUint32(buf[24:28], 1) // os_count = 1
	buf = append(buf, fsBody...)
	buf = append(buf, hsBody...)
	buf = append(buf, ssBody...)
	buf = append(buf, osBody...)
	return buf
}

func buildRndisFfsStrings() []byte {
	return buildFfsStringsList("GhostPort RNDIS", "GhostPort RNDIS Control", "GhostPort RNDIS Data")
}

// ==================== RNDIS 1.0 Control & Packet Framing ====================

type rndisProtocol struct {
	mu           sync.Mutex
	hostMAC      [6]byte
	initialized  bool
	packetFilter uint32
	respQueue    [][]byte

	dataActive   atomic.Bool
	maxTransfer  atomic.Uint32
	txOK         atomic.Uint32
	rxOK         atomic.Uint32
	txErr        atomic.Uint32
	rxErr        atomic.Uint32
}

func newRndisProtocol(hostMAC [6]byte) *rndisProtocol {
	p := &rndisProtocol{hostMAC: hostMAC}
	p.maxTransfer.Store(rndisMaxTransferSize)
	return p
}

func (r *rndisProtocol) IsDataActive() bool {
	return r.dataActive.Load()
}

func (r *rndisProtocol) MaxTransferSize() int {
	v := int(r.maxTransfer.Load())
	if v < 4096 || v > rndisMaxTransferSize {
		return rndisMaxTransferSize
	}
	return v
}

func (r *rndisProtocol) Reset() {
	r.mu.Lock()
	r.initialized = false
	r.packetFilter = 0
	r.respQueue = nil
	r.dataActive.Store(false)
	r.maxTransfer.Store(rndisMaxTransferSize)
	r.mu.Unlock()
}

func (r *rndisProtocol) PopResponse() []byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.respQueue) == 0 {
		return []byte{0}
	}
	resp := r.respQueue[0]
	r.respQueue = r.respQueue[1:]
	return resp
}

// HandleControl processes one RNDIS encapsulated control message and enqueues
// its response (returning true when the host should be notified via Interrupt IN).
func (r *rndisProtocol) HandleControl(msg []byte) bool {
	if len(msg) < 8 {
		return false
	}
	msgType := binary.LittleEndian.Uint32(msg[0:4])
	var resp []byte

	switch msgType {
	case rndisMsgInit:
		if len(msg) < 24 {
			return false
		}
		reqID := binary.LittleEndian.Uint32(msg[8:12])
		hostMaxXfer := binary.LittleEndian.Uint32(msg[20:24])
		negMaxXfer := uint32(rndisMaxTransferSize)
		if hostMaxXfer >= 4096 && hostMaxXfer < negMaxXfer {
			negMaxXfer = hostMaxXfer
		}
		r.mu.Lock()
		r.initialized = true
		r.packetFilter = 0
		r.respQueue = nil
		r.dataActive.Store(false)
		r.maxTransfer.Store(negMaxXfer)
		r.mu.Unlock()

		resp = make([]byte, 52)
		binary.LittleEndian.PutUint32(resp[0:4], rndisMsgInitC)
		binary.LittleEndian.PutUint32(resp[4:8], 52)
		binary.LittleEndian.PutUint32(resp[8:12], reqID)
		binary.LittleEndian.PutUint32(resp[12:16], rndisStatusSuccess)
		binary.LittleEndian.PutUint32(resp[16:20], 1)                   // MajorVersion
		binary.LittleEndian.PutUint32(resp[20:24], 0)                   // MinorVersion
		binary.LittleEndian.PutUint32(resp[24:28], 1)                   // DeviceFlags (connectionless)
		binary.LittleEndian.PutUint32(resp[28:32], 0)                   // Medium = 802.3
		binary.LittleEndian.PutUint32(resp[32:36], rndisMaxPktsPerXfer) // MaxPacketsPerTransfer
		binary.LittleEndian.PutUint32(resp[36:40], negMaxXfer)          // MaxTransferSize
		binary.LittleEndian.PutUint32(resp[40:44], 2)                   // PacketAlignmentFactor (2^2 = 4 bytes)
		binary.LittleEndian.PutUint32(resp[44:48], 0)
		binary.LittleEndian.PutUint32(resp[48:52], 0)

	case rndisMsgHalt:
		r.Reset()
		return false

	case rndisMsgQuery:
		if len(msg) < 28 {
			return false
		}
		reqID := binary.LittleEndian.Uint32(msg[8:12])
		oid := binary.LittleEndian.Uint32(msg[12:16])
		data, status := r.queryOID(oid)
		totalLen := uint32(24 + len(data))
		resp = make([]byte, totalLen)
		binary.LittleEndian.PutUint32(resp[0:4], rndisMsgQueryC)
		binary.LittleEndian.PutUint32(resp[4:8], totalLen)
		binary.LittleEndian.PutUint32(resp[8:12], reqID)
		binary.LittleEndian.PutUint32(resp[12:16], status)
		binary.LittleEndian.PutUint32(resp[16:20], uint32(len(data)))
		if len(data) > 0 {
			binary.LittleEndian.PutUint32(resp[20:24], 16) // offset from RequestID (byte 8) -> byte 24
			copy(resp[24:], data)
		}

	case rndisMsgSet:
		if len(msg) < 28 {
			return false
		}
		reqID := binary.LittleEndian.Uint32(msg[8:12])
		oid := binary.LittleEndian.Uint32(msg[12:16])
		infoLen := binary.LittleEndian.Uint32(msg[16:20])
		infoOff := binary.LittleEndian.Uint32(msg[20:24])
		var payload []byte
		start := 8 + int(infoOff)
		if start >= 8 && start+int(infoLen) <= len(msg) {
			payload = msg[start : start+int(infoLen)]
		}
		status := r.setOID(oid, payload)
		resp = make([]byte, 16)
		binary.LittleEndian.PutUint32(resp[0:4], rndisMsgSetC)
		binary.LittleEndian.PutUint32(resp[4:8], 16)
		binary.LittleEndian.PutUint32(resp[8:12], reqID)
		binary.LittleEndian.PutUint32(resp[12:16], status)

	case rndisMsgReset:
		r.mu.Lock()
		r.packetFilter = 0
		r.respQueue = nil
		r.dataActive.Store(false)
		r.mu.Unlock()
		resp = make([]byte, 16)
		binary.LittleEndian.PutUint32(resp[0:4], rndisMsgResetC)
		binary.LittleEndian.PutUint32(resp[4:8], 16)
		binary.LittleEndian.PutUint32(resp[8:12], rndisStatusSuccess)
		binary.LittleEndian.PutUint32(resp[12:16], 1) // AddressingReset

	case rndisMsgKeepAlive:
		if len(msg) < 12 {
			return false
		}
		reqID := binary.LittleEndian.Uint32(msg[8:12])
		resp = make([]byte, 16)
		binary.LittleEndian.PutUint32(resp[0:4], rndisMsgKeepAliveC)
		binary.LittleEndian.PutUint32(resp[4:8], 16)
		binary.LittleEndian.PutUint32(resp[8:12], reqID)
		binary.LittleEndian.PutUint32(resp[12:16], rndisStatusSuccess)

	default:
		return false
	}

	if resp == nil {
		return false
	}
	r.mu.Lock()
	r.respQueue = append(r.respQueue, resp)
	r.mu.Unlock()
	return true
}

func (r *rndisProtocol) queryOID(oid uint32) ([]byte, uint32) {
	u32 := func(v uint32) []byte {
		b := make([]byte, 4)
		binary.LittleEndian.PutUint32(b, v)
		return b
	}
	switch oid {
	case oidGenSupportedList:
		b := make([]byte, len(rndisSupportedOIDs)*4)
		for i, id := range rndisSupportedOIDs {
			binary.LittleEndian.PutUint32(b[i*4:], id)
		}
		return b, rndisStatusSuccess
	case oidGenHardwareStatus:
		return u32(0), rndisStatusSuccess // NdisHardwareStatusReady
	case oidGenMediaSupported, oidGenMediaInUse:
		return u32(0), rndisStatusSuccess // NdisMedium802_3
	case oidGenMaximumFrameSize:
		return u32(rndisMTU), rndisStatusSuccess
	case oidGenLinkSpeed:
		return u32(currentUsbLinkSpeed100bps()), rndisStatusSuccess
	case oidGenTransmitBlockSize, oidGenReceiveBlockSize, oidGenMaximumTotalSize:
		return u32(rndisMaxEthFrame), rndisStatusSuccess
	case oidGenVendorID:
		return u32(0x00475000), rndisStatusSuccess
	case oidGenVendorDescription:
		return []byte("GhostPort USB RNDIS\x00"), rndisStatusSuccess
	case oidGenCurrentPacketFilter:
		r.mu.Lock()
		pf := r.packetFilter
		r.mu.Unlock()
		return u32(pf), rndisStatusSuccess
	case oidGenMediaConnectStatus:
		return u32(0), rndisStatusSuccess // Connected
	case oidGenPhysicalMedium:
		return u32(0), rndisStatusSuccess
	case oidGenXmitOK:
		return u32(r.txOK.Load()), rndisStatusSuccess
	case oidGenRcvOK:
		return u32(r.rxOK.Load()), rndisStatusSuccess
	case oidGenXmitError:
		return u32(r.txErr.Load()), rndisStatusSuccess
	case oidGenRcvError:
		return u32(r.rxErr.Load()), rndisStatusSuccess
	case oidGenRcvNoBuffer, oid8023RcvErrorAlignment, oid8023XmitOneCollision, oid8023XmitMoreCollisions:
		return u32(0), rndisStatusSuccess
	case oid8023PermanentAddress, oid8023CurrentAddress:
		mac := r.hostMAC
		return mac[:], rndisStatusSuccess
	case oid8023MaximumListSize:
		return u32(32), rndisStatusSuccess
	default:
		return nil, rndisStatusNotSupported
	}
}

func (r *rndisProtocol) setOID(oid uint32, payload []byte) uint32 {
	switch oid {
	case oidGenCurrentPacketFilter:
		if len(payload) < 4 {
			return rndisStatusFailure
		}
		pf := binary.LittleEndian.Uint32(payload[0:4])
		r.mu.Lock()
		r.packetFilter = pf
		r.dataActive.Store(r.initialized && pf != 0)
		r.mu.Unlock()
		return rndisStatusSuccess
	case oid8023MulticastList:
		return rndisStatusSuccess
	default:
		return rndisStatusNotSupported
	}
}

// encodeRndisPackets packs one or more Ethernet frames into a single aligned
// RNDIS_MSG_PACKET USB Bulk IN transfer (appending 1 pad byte on 512B boundaries
// to avoid USB ZLP stalls without changing MessageLength).
func encodeRndisPackets(frames [][]byte) []byte {
	var out bytes.Buffer
	for idx, frame := range frames {
		if len(frame) == 0 {
			continue
		}
		msgLen := uint32(rndisPacketHeaderSize + len(frame))
		// Align multi-packet boundaries to 4 bytes (PacketAlignmentFactor = 2)
		paddedLen := msgLen
		if idx < len(frames)-1 {
			paddedLen = (msgLen + 3) &^ 3
		}
		var hdr [rndisPacketHeaderSize]byte
		binary.LittleEndian.PutUint32(hdr[0:4], rndisMsgPacket)
		binary.LittleEndian.PutUint32(hdr[4:8], paddedLen)
		binary.LittleEndian.PutUint32(hdr[8:12], 36) // DataOffset from byte 8 -> byte 44
		binary.LittleEndian.PutUint32(hdr[12:16], uint32(len(frame)))
		out.Write(hdr[:])
		out.Write(frame)
		for i := msgLen; i < paddedLen; i++ {
			out.WriteByte(0)
		}
	}
	res := out.Bytes()
	// Avoid exact 64/512/1024-byte short-packet ambiguity (same technique as Linux f_rndis.c)
	if len(res) > 0 && len(res)%64 == 0 {
		res = append(res, 0)
	}
	return res
}

// decodeRndisPackets unpacks one or more RNDIS_MSG_PACKET messages from a Bulk OUT transfer.
func decodeRndisPackets(buf []byte) [][]byte {
	var frames [][]byte
	off := 0
	for off+rndisPacketHeaderSize <= len(buf) {
		msgType := binary.LittleEndian.Uint32(buf[off : off+4])
		msgLen := int(binary.LittleEndian.Uint32(buf[off+4 : off+8]))
		if msgType != rndisMsgPacket || msgLen < rndisPacketHeaderSize || off+msgLen > len(buf) {
			break
		}
		dataOff := int(binary.LittleEndian.Uint32(buf[off+8 : off+12]))
		dataLen := int(binary.LittleEndian.Uint32(buf[off+12 : off+16]))
		start := off + 8 + dataOff
		if dataOff >= 36 && dataLen > 0 && start+dataLen <= off+msgLen {
			f := make([]byte, dataLen)
			copy(f, buf[start:start+dataLen])
			frames = append(frames, f)
		}
		off += msgLen
	}
	return frames
}

// decodeRndisPacketsInto appends zero-copy slices pointing into buf (valid until
// buf is reused/resubmitted) into dst and returns the updated slice.
func decodeRndisPacketsInto(buf []byte, dst [][]byte) [][]byte {
	off := 0
	for off+rndisPacketHeaderSize <= len(buf) {
		msgType := binary.LittleEndian.Uint32(buf[off : off+4])
		msgLen := int(binary.LittleEndian.Uint32(buf[off+4 : off+8]))
		if msgType != rndisMsgPacket || msgLen < rndisPacketHeaderSize || off+msgLen > len(buf) {
			break
		}
		dataOff := int(binary.LittleEndian.Uint32(buf[off+8 : off+12]))
		dataLen := int(binary.LittleEndian.Uint32(buf[off+12 : off+16]))
		start := off + 8 + dataOff
		if dataOff >= 36 && dataLen > 0 && start+dataLen <= off+msgLen {
			dst = append(dst, buf[start:start+dataLen])
		}
		off += msgLen
	}
	return dst
}

// currentUsbLinkSpeed100bps queries Linux UDC current_speed and returns the
// corresponding RNDIS OID_GEN_LINK_SPEED in units of 100 bps.
func currentUsbLinkSpeed100bps() uint32 {
	matches, _ := filepath.Glob("/sys/class/udc/*/current_speed")
	for _, p := range matches {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		spd := strings.TrimSpace(string(b))
		switch spd {
		case "super-speed-plus":
			return 75000000 // 7.5 Gbps (USB 3.2 Gen 2 10G effective payload rate)
		case "super-speed":
			return 37500000 // 3.75 Gbps (~3.8 Gbps in Windows, matching USB 3.0 NCM)
		case "high-speed":
			return 4250000 // 425 Mbps
		case "full-speed":
			return 120000 // 12 Mbps
		}
	}
	return 4250000
}

// appendRndisPacketInto writes one 4-byte-aligned RNDIS_MSG_PACKET directly into dst[off:]
// without any heap allocations. Returns the new write offset, or -1 if it would exceed maxBytes-1
// (always reserving 1 byte for ZLP-avoidance padding on 64B boundaries).
func appendRndisPacketInto(dst []byte, off int, frame []byte, maxBytes int) int {
	if len(frame) == 0 {
		return off
	}
	msgLen := rndisPacketHeaderSize + len(frame)
	paddedLen := (msgLen + 3) &^ 3
	if off+paddedLen > maxBytes-1 || off+paddedLen > len(dst)-1 {
		return -1
	}
	// Clear fixed 44-byte header and write essential RNDIS_MSG_PACKET fields
	clear(dst[off : off+rndisPacketHeaderSize])
	binary.LittleEndian.PutUint32(dst[off+0:off+4], rndisMsgPacket)
	binary.LittleEndian.PutUint32(dst[off+4:off+8], uint32(paddedLen))
	binary.LittleEndian.PutUint32(dst[off+8:off+12], 36)
	binary.LittleEndian.PutUint32(dst[off+12:off+16], uint32(len(frame)))
	copy(dst[off+rndisPacketHeaderSize:off+msgLen], frame)
	for i := msgLen; i < paddedLen; i++ {
		dst[off+i] = 0
	}
	return off + paddedLen
}

// ==================== FunctionFS RNDIS Bridge Runtime ====================

type rndisFfsBridge struct {
	ffsDir  string
	ep0Fd       int
	netDev      l2FastDev
	proto       *rndisProtocol
	verbose     bool
	onUSBActive func(active bool, reason string)

	stopping atomic.Bool
	stateMu  sync.Mutex
	enabled  bool
	ep1Fd    int // Interrupt IN
	ep2Fd    int // Bulk IN
	ep3Fd    int // Bulk OUT

	rxTid  atomic.Int32
	txTid  atomic.Int32
	notify chan struct{}
}

func (b *rndisFfsBridge) setUSBActive(active bool, reason string) {
	if b.onUSBActive != nil {
		b.onUSBActive(active, reason)
	}
}

func startRndisFfsBridge(ffsDir string, netDev l2FastDev, verbose bool, onUSBActive func(bool, string)) (func(), error) {
	ep0Path := filepath.Join(ffsDir, "ep0")
	ep0Fd, err := syscall.Open(ep0Path, syscall.O_RDWR, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", ep0Path, err)
	}
	descs := buildRndisFfsDescriptors()
	if err := writeAll(ep0Fd, descs); err != nil {
		_ = syscall.Close(ep0Fd)
		return nil, fmt.Errorf("write RNDIS FunctionFS descriptors (%d bytes): %w", len(descs), err)
	}
	strs := buildRndisFfsStrings()
	if err := writeAll(ep0Fd, strs); err != nil {
		_ = syscall.Close(ep0Fd)
		return nil, fmt.Errorf("write RNDIS FunctionFS strings: %w", err)
	}
	if err := setEp0NonBlock(ep0Fd); err != nil {
		_ = syscall.Close(ep0Fd)
		return nil, fmt.Errorf("set O_NONBLOCK on %s: %w", ep0Path, err)
	}

	b := &rndisFfsBridge{
		ffsDir: ffsDir,
		ep0Fd:  ep0Fd,
		netDev: netDev,
		// Locally administered deterministic host-side MAC for GhostPort RNDIS
		proto:       newRndisProtocol([6]byte{0x02, 0x47, 0x50, 0x52, 0x4E, 0x02}),
		verbose:     verbose,
		onUSBActive: onUSBActive,
		ep1Fd:       -1,
		ep2Fd:   -1,
		ep3Fd:   -1,
		notify:  make(chan struct{}, 16),
	}

	go b.runEp0Loop()
	go b.runBulkInLoop()
	go b.runBulkOutLoop()
	go b.runNotifyLoop()

	return func() {
		b.stopping.Store(true)
		b.deactivateEndpoints()
		_ = syscall.Close(b.ep0Fd)
	}, nil
}

func (b *rndisFfsBridge) activateEndpoints() {
	b.stateMu.Lock()
	defer b.stateMu.Unlock()
	if b.stopping.Load() {
		return
	}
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

func (b *rndisFfsBridge) deactivateEndpoints() {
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
	b.proto.Reset()
}

func (b *rndisFfsBridge) runEp0Loop() {
	defer b.setUSBActive(false, "rndis_ep0_exit")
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
			log.Printf("[rndis-ep0] read error: %v", err)
			return
		}
		if n < 12 {
			continue
		}
		switch ev[8] {
		case ffsEventBind:
			log.Printf("[rndis-ep0] FUNCTIONFS_BIND")
		case ffsEventUnbind:
			log.Printf("[rndis-ep0] FUNCTIONFS_UNBIND")
			b.setUSBActive(false, "FUNCTIONFS_UNBIND")
			b.deactivateEndpoints()
		case ffsEventEnable:
			log.Printf("[rndis-ep0] FUNCTIONFS_ENABLE")
			b.setUSBActive(true, "FUNCTIONFS_ENABLE")
			b.activateEndpoints()
		case ffsEventDisable:
			log.Printf("[rndis-ep0] FUNCTIONFS_DISABLE")
			b.setUSBActive(false, "FUNCTIONFS_DISABLE")
			b.deactivateEndpoints()
		case ffsEventSuspend:
			if b.verbose {
				log.Printf("[rndis-ep0] FUNCTIONFS_SUSPEND")
			}
			b.setUSBActive(false, "FUNCTIONFS_SUSPEND")
		case ffsEventResume:
			if b.verbose {
				log.Printf("[rndis-ep0] FUNCTIONFS_RESUME")
			}
			b.setUSBActive(true, "FUNCTIONFS_RESUME")
		case ffsEventSetup:
			reqType, req, _, _, wLength := parseFfsSetupEvent(ev[:])
			b.handleSetup(reqType, req, wLength)
		}
	}
}

func (b *rndisFfsBridge) handleSetup(reqType, req byte, wLength uint16) {
	// Host -> Device: SEND_ENCAPSULATED_COMMAND (0x21, 0x00)
	if reqType == 0x21 && req == usbReqSendEncapCmd {
		buf := make([]byte, wLength)
		if wLength > 0 {
			n, err := ep0SetupRead(b.ep0Fd, buf)
			if err != nil {
				return
			}
			buf = buf[:n]
		} else {
			_, _ = ep0SetupRead(b.ep0Fd, nil)
		}
		if b.proto.HandleControl(buf) {
			select {
			case b.notify <- struct{}{}:
			default:
			}
		}
		return
	}
	// Device -> Host: GET_ENCAPSULATED_RESPONSE (0xA1, 0x01)
	if reqType == 0xA1 && req == usbReqGetEncapResp {
		resp := b.proto.PopResponse()
		if int(wLength) < len(resp) {
			resp = resp[:wLength]
		}
		_, _ = ep0SetupWrite(b.ep0Fd, resp)
		return
	}
	stallEp0(b.ep0Fd, reqType)
}

func (b *rndisFfsBridge) runNotifyLoop() {
	respAvail := []byte{0x01, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}
	for !b.stopping.Load() {
		select {
		case <-b.notify:
			b.stateMu.Lock()
			ep1 := b.ep1Fd
			b.stateMu.Unlock()
			if ep1 >= 0 {
				_, _ = rawBulkWrite(ep1, respAvail)
			}
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// runBulkInLoop drains Ethernet frames directly from the zero-copy l2FastDev ring,
// packs up to rndisMaxPktsPerXfer frames directly into pre-allocated Linux AIO slots
// (zero heap allocations, zero intermediate Go channels), and keeps up to 16 USB Bulk IN
// transfers in flight concurrently on DWC3.
func (b *rndisFfsBridge) runBulkInLoop() {
	for !b.stopping.Load() {
		b.stateMu.Lock()
		ep2 := b.ep2Fd
		en := b.enabled
		b.stateMu.Unlock()
		if !en || ep2 < 0 {
			time.Sleep(25 * time.Millisecond)
			continue
		}

		aio, err := newFfsAioRing(ep2, true, rndisAioDepth, rndisAioSlotSize)
		if err != nil {
			log.Printf("[rndis-tx] Linux AIO init failed (%v); using synchronous bulk IN fallback", err)
			b.runBulkInSync(ep2)
			continue
		}
		log.Printf("[rndis-tx] Linux AIO Bulk IN active (depth=%d, slot=%dB, netdev=%s)", rndisAioDepth, rndisAioSlotSize, b.netDev.Kind())
		b.runBulkInAio(ep2, aio)
		aio.Close()
	}
}

func (b *rndisFfsBridge) runBulkInAio(ep2 int, aio *ffsAioRing) {
	var slotPkts [rndisAioDepth]uint32
	idxArr := make([]int, 1)
	lenArr := make([]int, 1)

	for !b.stopping.Load() {
		b.stateMu.Lock()
		stillSame := b.enabled && b.ep2Fd == ep2
		b.stateMu.Unlock()
		if !stillSame {
			return
		}

		// Non-blocking reap of any completed USB Bulk IN transfers first
		if aio.Inflight() > 0 {
			if evts, rerr := aio.Reap(0, 0); rerr == nil {
				for _, ev := range evts {
					idx := int(ev.Data)
					cnt := slotPkts[idx]
					slotPkts[idx] = 0
					if ev.Res < 0 {
						b.proto.txErr.Add(cnt)
					} else {
						b.proto.txOK.Add(cnt)
					}
					aio.PushFreeSlot(idx)
				}
			}
		}

		// If all 16 AIO slots are in flight on USB, block until at least 1 completes
		if aio.FreeCount() == 0 {
			evts, rerr := aio.Reap(1, 50*time.Millisecond)
			if rerr != nil {
				return
			}
			for _, ev := range evts {
				idx := int(ev.Data)
				cnt := slotPkts[idx]
				slotPkts[idx] = 0
				if ev.Res < 0 {
					b.proto.txErr.Add(cnt)
					aio.PushFreeSlot(idx)
					if ev.Res == -int64(syscall.ESHUTDOWN) || ev.Res == -int64(syscall.ENODEV) {
						return
					}
					continue
				}
				b.proto.txOK.Add(cnt)
				aio.PushFreeSlot(idx)
			}
			if aio.FreeCount() == 0 {
				continue
			}
		}

		if !b.proto.IsDataActive() {
			// Drain idle frames while host hasn't enabled RNDIS packet filter yet
			_, _ = b.netDev.ReadBatch(30, func(frame []byte) bool { return true })
			continue
		}

		slotIdx, slotBuf, ok := aio.PopFreeSlot()
		if !ok {
			continue
		}

		maxBytes := b.proto.MaxTransferSize()
		off := 0
		pktCount := 0
		_, rerr := b.netDev.ReadBatch(30, func(frame []byte) bool {
			if pktCount >= rndisMaxPktsPerXfer {
				return false
			}
			nextOff := appendRndisPacketInto(slotBuf, off, frame, maxBytes)
			if nextOff < 0 {
				if pktCount == 0 {
					// Oversized single frame: drop to avoid wedging ring
					b.proto.txErr.Add(1)
					return true
				}
				return false
			}
			off = nextOff
			pktCount++
			return true
		})
		if rerr != nil {
			aio.PushFreeSlot(slotIdx)
			if b.stopping.Load() {
				return
			}
			time.Sleep(5 * time.Millisecond)
			continue
		}
		if pktCount == 0 {
			aio.PushFreeSlot(slotIdx)
			continue
		}

		// Avoid 64/512/1024-byte ZLP short-packet ambiguity (same technique as Linux f_rndis.c)
		if off%64 == 0 {
			slotBuf[off] = 0
			off++
		}
		slotPkts[slotIdx] = uint32(pktCount)
		idxArr[0] = slotIdx
		lenArr[0] = off
		if _, serr := aio.SubmitBatch(idxArr, lenArr); serr != nil {
			slotPkts[slotIdx] = 0
			aio.PushFreeSlot(slotIdx)
			b.proto.txErr.Add(uint32(pktCount))
			if errors.Is(serr, syscall.ESHUTDOWN) || errors.Is(serr, syscall.ENODEV) || errors.Is(serr, syscall.EBADF) {
				return
			}
		}
	}
}

func (b *rndisFfsBridge) runBulkInSync(ep2 int) {
	slotBuf := make([]byte, rndisAioSlotSize)
	for !b.stopping.Load() {
		b.stateMu.Lock()
		stillSame := b.enabled && b.ep2Fd == ep2
		b.stateMu.Unlock()
		if !stillSame {
			return
		}
		if !b.proto.IsDataActive() {
			_, _ = b.netDev.ReadBatch(30, func(frame []byte) bool { return true })
			continue
		}
		maxBytes := b.proto.MaxTransferSize()
		off := 0
		pktCount := 0
		_, _ = b.netDev.ReadBatch(30, func(frame []byte) bool {
			if pktCount >= rndisMaxPktsPerXfer {
				return false
			}
			nextOff := appendRndisPacketInto(slotBuf, off, frame, maxBytes)
			if nextOff < 0 {
				return pktCount == 0
			}
			off = nextOff
			pktCount++
			return true
		})
		if pktCount == 0 {
			continue
		}
		if off%64 == 0 {
			slotBuf[off] = 0
			off++
		}
		if err := writeBulkAllTracked(ep2, slotBuf[:off], &b.txTid); err != nil {
			b.proto.txErr.Add(uint32(pktCount))
			return
		}
		b.proto.txOK.Add(uint32(pktCount))
	}
}

// runBulkOutLoop keeps 16 Linux AIO Bulk OUT requests queued concurrently on ep3,
// decodes RNDIS packets without per-frame heap copies, and injects them in one
// PACKET_MMAP WriteBatch flush into the kernel network stack.
func (b *rndisFfsBridge) runBulkOutLoop() {
	for !b.stopping.Load() {
		b.stateMu.Lock()
		ep3 := b.ep3Fd
		en := b.enabled
		b.stateMu.Unlock()
		if !en || ep3 < 0 {
			time.Sleep(25 * time.Millisecond)
			continue
		}

		aio, err := newFfsAioRing(ep3, false, rndisAioDepth, rndisAioSlotSize)
		if err != nil {
			log.Printf("[rndis-rx] Linux AIO init failed (%v); using synchronous bulk OUT fallback", err)
			b.runBulkOutSync(ep3)
			continue
		}
		log.Printf("[rndis-rx] Linux AIO Bulk OUT active (depth=%d, slot=%dB, netdev=%s)", rndisAioDepth, rndisAioSlotSize, b.netDev.Kind())
		b.runBulkOutAio(ep3, aio)
		aio.Close()
	}
}

func (b *rndisFfsBridge) runBulkOutAio(ep3 int, aio *ffsAioRing) {
	allIdx := make([]int, rndisAioDepth)
	allLen := make([]int, rndisAioDepth)
	for i := 0; i < rndisAioDepth; i++ {
		idx, _, _ := aio.PopFreeSlot()
		allIdx[i] = idx
		allLen[i] = rndisMaxTransferSize
	}
	if _, err := aio.SubmitBatch(allIdx, allLen); err != nil {
		return
	}

	frames := make([][]byte, 0, 128)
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
		if len(evts) == 0 {
			continue
		}

		frames = frames[:0]
		resubIdx = resubIdx[:0]
		resubLen = resubLen[:0]
		fatal := false

		for _, ev := range evts {
			idx := int(ev.Data)
			if ev.Res < 0 {
				if ev.Res == -int64(syscall.ESHUTDOWN) || ev.Res == -int64(syscall.ENODEV) || ev.Res == -int64(syscall.EBADF) {
					fatal = true
				}
				resubIdx = append(resubIdx, idx)
				resubLen = append(resubLen, rndisMaxTransferSize)
				continue
			}
			n := int(ev.Res)
			if n >= rndisPacketHeaderSize {
				frames = decodeRndisPacketsInto(aio.SlotBuf(idx)[:n], frames)
			}
			resubIdx = append(resubIdx, idx)
			resubLen = append(resubLen, rndisMaxTransferSize)
		}

		if len(frames) > 0 {
			written, werr := b.netDev.WriteBatch(frames)
			b.proto.rxOK.Add(uint32(written))
			if werr != nil || written < len(frames) {
				b.proto.rxErr.Add(uint32(len(frames) - written))
			}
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

func (b *rndisFfsBridge) runBulkOutSync(ep3 int) {
	buf := make([]byte, rndisMaxTransferSize)
	frames := make([][]byte, 0, 32)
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
		if n < rndisPacketHeaderSize {
			continue
		}
		frames = decodeRndisPacketsInto(buf[:n], frames[:0])
		if len(frames) > 0 {
			written, werr := b.netDev.WriteBatch(frames)
			b.proto.rxOK.Add(uint32(written))
			if werr != nil || written < len(frames) {
				b.proto.rxErr.Add(uint32(len(frames) - written))
			}
		}
	}
}
