package main

import (
	"bufio"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// ==================== Binary Touch Wire Protocol (Port 22293) ====================

const (
	touchFrameSize       = 36
	touchMaxContacts     = 5
	touchFrameMultitouch = 0x01
	touchFrameMouse      = 0x02
	touchFrameRelease    = 0x03

	contactFlagTipDown    = 0x10
	contactFlagConfidence = 0x20

	hidMaxCoord = 4095

	// USB HID Descriptor & Request Constants
	usbDTInterface  = 0x04
	usbDTEndpoint   = 0x05
	usbDTSSComp     = 0x30
	usbClassHID     = 0x03
	hidDTHid        = 0x21
	hidDTReport     = 0x22
	usbReqGetDesc   = 0x06
	hidReqGetReport = 0x01
	hidReqGetIdle   = 0x02
	hidReqGetProto  = 0x03
	hidReqSetReport = 0x09
	hidReqSetIdle   = 0x0A
	hidReqSetProto  = 0x0B

	hidReportTypeInput   = 0x01
	hidReportTypeOutput  = 0x02
	hidReportTypeFeature = 0x03

	hidWakeLockName = "ghostport_hid"
)

// TouchContact represents one finger slot in the 36-byte wire protocol.
type TouchContact struct {
	ID         uint8  // 0..15
	TipDown    bool   // bit 4 (0x10)
	Confidence bool   // bit 5 (0x20)
	Pressure   uint8  // 0..255
	X          uint16 // 0..4095
	Y          uint16 // 0..4095
}

// TouchFrame represents a decoded 36-byte frame received over TCP port 22293.
type TouchFrame struct {
	FrameType    uint8
	Buttons      uint8
	ContactCount uint8
	Flags        uint8
	ScanTime     uint16
	MouseDX      int8
	MouseDY      int8
	MouseWheel   int8
	Contacts     [touchMaxContacts]TouchContact
}

func clampU16(v, max uint16) uint16 {
	if v > max {
		return max
	}
	return v
}

func clampI8(v, minVal, maxVal int8) int8 {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

func clampInt(v, minVal, maxVal int) int {
	if v < minVal {
		return minVal
	}
	if v > maxVal {
		return maxVal
	}
	return v
}

// parseTouchFrame decodes a fixed 36-byte little-endian touch/mouse wire frame.
func parseTouchFrame(raw []byte) (TouchFrame, error) {
	if len(raw) != touchFrameSize {
		return TouchFrame{}, fmt.Errorf("invalid touch frame size %d (expected %d)", len(raw), touchFrameSize)
	}
	var f TouchFrame
	f.FrameType = raw[0]
	f.Buttons = raw[1]

	switch f.FrameType {
	case touchFrameMultitouch:
		cnt := raw[2]
		if cnt > touchMaxContacts {
			cnt = touchMaxContacts
		}
		f.ContactCount = cnt
		f.Flags = raw[3]
		f.ScanTime = binary.LittleEndian.Uint16(raw[4:6])
		for i := 0; i < touchMaxContacts; i++ {
			off := 6 + i*6
			idFlags := raw[off]
			f.Contacts[i] = TouchContact{
				ID:         idFlags & 0x0F,
				TipDown:    (idFlags & contactFlagTipDown) != 0,
				Confidence: (idFlags & contactFlagConfidence) != 0,
				Pressure:   raw[off+1],
				X:          clampU16(binary.LittleEndian.Uint16(raw[off+2:off+4]), hidMaxCoord),
				Y:          clampU16(binary.LittleEndian.Uint16(raw[off+4:off+6]), hidMaxCoord),
			}
		}
	case touchFrameMouse:
		f.MouseDX = int8(raw[2])
		f.MouseDY = int8(raw[3])
		f.MouseWheel = int8(raw[4])
	case touchFrameRelease:
		f.Buttons = 0
		f.ContactCount = 0
		f.ScanTime = binary.LittleEndian.Uint16(raw[4:6])
	default:
		return TouchFrame{}, fmt.Errorf("unknown touch frame type 0x%02x", f.FrameType)
	}
	return f, nil
}

// marshalTouchFrame encodes a TouchFrame into the fixed 36-byte little-endian wire format.
func marshalTouchFrame(f TouchFrame) [touchFrameSize]byte {
	var raw [touchFrameSize]byte
	raw[0] = f.FrameType
	raw[1] = f.Buttons
	switch f.FrameType {
	case touchFrameMultitouch:
		cnt := f.ContactCount
		if cnt > touchMaxContacts {
			cnt = touchMaxContacts
		}
		raw[2] = cnt
		raw[3] = f.Flags
		binary.LittleEndian.PutUint16(raw[4:6], f.ScanTime)
		for i := 0; i < touchMaxContacts; i++ {
			off := 6 + i*6
			c := f.Contacts[i]
			idFlags := c.ID & 0x0F
			if c.TipDown {
				idFlags |= contactFlagTipDown
			}
			if c.Confidence {
				idFlags |= contactFlagConfidence
			}
			raw[off] = idFlags
			raw[off+1] = c.Pressure
			binary.LittleEndian.PutUint16(raw[off+2:off+4], clampU16(c.X, hidMaxCoord))
			binary.LittleEndian.PutUint16(raw[off+4:off+6], clampU16(c.Y, hidMaxCoord))
		}
	case touchFrameMouse:
		raw[2] = byte(f.MouseDX)
		raw[3] = byte(f.MouseDY)
		raw[4] = byte(f.MouseWheel)
	case touchFrameRelease:
		raw[1] = 0
		binary.LittleEndian.PutUint16(raw[4:6], f.ScanTime)
	}
	return raw
}

func monotonicScanTime100us(start time.Time) uint16 {
	return uint16(time.Since(start).Microseconds() / 100)
}

// ==================== Fallback Relative Mouse Delta Translator ====================

// mouseDeltaFallback converts absolute 0..4095 single-finger movement into smooth
// relative mouse deltas when the USB host has not yet enabled PTP/Apple Multitouch
// (e.g. BIOS, UEFI, GRUB, or pre-enumeration Windows/macOS).
type mouseDeltaFallback struct {
	active  bool
	trackID uint8
	lastX   int
	lastY   int
	remX    int
	remY    int
}

func (m *mouseDeltaFallback) Reset() {
	m.active = false
	m.remX = 0
	m.remY = 0
}

func (m *mouseDeltaFallback) Update(frame TouchFrame) (dx, dy int8) {
	if frame.ContactCount == 0 {
		m.Reset()
		return 0, 0
	}
	// Find first actively touching finger (prefer continuing trackID if present)
	idx := -1
	for i := 0; i < int(frame.ContactCount) && i < touchMaxContacts; i++ {
		c := frame.Contacts[i]
		if !c.TipDown {
			continue
		}
		if m.active && c.ID == m.trackID {
			idx = i
			break
		}
		if idx < 0 {
			idx = i
		}
	}
	if idx < 0 {
		m.Reset()
		return 0, 0
	}
	c := frame.Contacts[idx]
	curX := int(c.X)
	curY := int(c.Y)
	if !m.active || c.ID != m.trackID {
		m.active = true
		m.trackID = c.ID
		m.lastX = curX
		m.lastY = curY
		m.remX = 0
		m.remY = 0
		return 0, 0
	}
	const scaleDiv = 4
	rawDX := (curX - m.lastX) + m.remX
	rawDY := (curY - m.lastY) + m.remY
	m.lastX = curX
	m.lastY = curY
	stepX := rawDX / scaleDiv
	stepY := rawDY / scaleDiv
	m.remX = rawDX - stepX*scaleDiv
	m.remY = rawDY - stepY*scaleDiv
	return int8(clampInt(stepX, -127, 127)), int8(clampInt(stepY, -127, 127))
}

// ==================== HID Profile Interface ====================

type hidProfile interface {
	ModeName() string
	InterfaceString() string
	ReportDescriptor() []byte
	Reset()
	HandleGetReport(reportType, reportID byte, wLength uint16) ([]byte, bool)
	HandleSetReport(reportType, reportID byte, data []byte) bool
	EncodeFrame(frame TouchFrame) [][]byte
	ReleaseReports(scanTime uint16) [][]byte
}

// ==================== FunctionFS HID Descriptor Builders ====================

// buildHidClassDescriptor returns the 9-byte USB HID Class Descriptor (0x21).
func buildHidClassDescriptor(reportDescLen uint16) []byte {
	return []byte{
		9,                         // bLength
		hidDTHid,                  // bDescriptorType = 0x21 (HID)
		0x11, 0x01,                // bcdHID = 0x0111 (HID 1.11)
		0x00,                      // bCountryCode = 0
		0x01,                      // bNumDescriptors = 1
		hidDTReport,               // bDescriptorType[0] = 0x22 (Report)
		byte(reportDescLen),       // wDescriptorLength low byte
		byte(reportDescLen >> 8),  // wDescriptorLength high byte
	}
}

// buildHidDescriptors builds the FunctionFS v2 descriptors block for a 1000 Hz
// Interrupt IN HID gadget interface across Full-Speed, High-Speed, and SuperSpeed.
func buildHidDescriptors(reportDescLen uint16) []byte {
	intf := []byte{
		9,              // bLength
		usbDTInterface, // USB_DT_INTERFACE
		0,              // bInterfaceNumber (remapped by FunctionFS in composite mode)
		0,              // bAlternateSetting
		1,              // bNumEndpoints (Interrupt IN 0x81)
		usbClassHID,    // bInterfaceClass = 0x03 (HID)
		0x00,           // bInterfaceSubClass = 0 (None; required for Report IDs)
		0x00,           // bInterfaceProtocol = 0 (None)
		1,              // iInterface
	}
	hidDesc := buildHidClassDescriptor(reportDescLen)

	// Interrupt IN 0x81: wMaxPacketSize = 64, 1000 Hz polling across FS/HS/SS!
	// FS: bInterval = 1 -> 1 ms (1000 Hz)
	fsIn := []byte{7, usbDTEndpoint, 0x81, 0x03, 64, 0, 1}
	// HS: bInterval = 4 -> 2^(4-1) * 125us = 1 ms (1000 Hz)
	hsIn := []byte{7, usbDTEndpoint, 0x81, 0x03, 64, 0, 4}
	// SS: bInterval = 4 -> 2^(4-1) * 125us = 1 ms (1000 Hz) + SS Endpoint Companion (wBytesPerInterval = 64)
	ssIn := []byte{7, usbDTEndpoint, 0x81, 0x03, 64, 0, 4}
	ssComp := []byte{6, usbDTSSComp, 0, 0, 64, 0}

	var body []byte
	body = append(body, intf...)
	body = append(body, hidDesc...)
	body = append(body, fsIn...)

	body = append(body, intf...)
	body = append(body, hidDesc...)
	body = append(body, hsIn...)

	body = append(body, intf...)
	body = append(body, hidDesc...)
	body = append(body, ssIn...)
	body = append(body, ssComp...)

	totalLen := uint32(24 + len(body))
	buf := make([]byte, 24, totalLen)
	binary.LittleEndian.PutUint32(buf[0:4], ffsDescriptorsMagicV2)
	binary.LittleEndian.PutUint32(buf[4:8], totalLen)
	binary.LittleEndian.PutUint32(buf[8:12], ffsHasFSDesc|ffsHasHSDesc|ffsHasSSDesc)
	binary.LittleEndian.PutUint32(buf[12:16], 3) // FS: intf + hid + ep1_in
	binary.LittleEndian.PutUint32(buf[16:20], 3) // HS: intf + hid + ep1_in
	binary.LittleEndian.PutUint32(buf[20:24], 4) // SS: intf + hid + ep1_in + ss_comp
	buf = append(buf, body...)
	return buf
}

func buildHidStrings(ifaceName string) []byte {
	str := ifaceName
	if !strings.HasSuffix(str, "\x00") {
		str += "\x00"
	}
	totalLen := uint32(16 + 2 + len(str))
	buf := make([]byte, 18, totalLen)
	binary.LittleEndian.PutUint32(buf[0:4], ffsStringsMagic)
	binary.LittleEndian.PutUint32(buf[4:8], totalLen)
	binary.LittleEndian.PutUint32(buf[8:12], 1)
	binary.LittleEndian.PutUint32(buf[12:16], 1)
	binary.LittleEndian.PutUint16(buf[16:18], 0x0409)
	buf = append(buf, []byte(str)...)
	return buf
}

// ==================== HID Engine (EP0 + Interrupt IN + TCP Stream) ====================

type hidEngine struct {
	ep0Fd     int
	epInFd    int
	ffsDir    string
	profile   hidProfile
	hidDesc   []byte
	tokenFile string
	verbose   bool
	wakeLock  *usbWakeLock
	startTime time.Time

	enabled  atomic.Bool
	stopping atomic.Bool
	epInTid  atomic.Int32

	epInMu   sync.Mutex
	ctrlMu   sync.Mutex
	idleRate byte
	protocol byte // 1 = Report Protocol (USB HID default)

	clientMu   sync.Mutex
	activeConn net.Conn

	// Optional test override for Interrupt IN writes (nil in production -> rawBulkWriteTracked(epInFd))
	writeReportFn func(pkt []byte) error
}

func newHidEngine(ep0Fd, epInFd int, profile hidProfile, tokenFile string, verbose bool) *hidEngine {
	return &hidEngine{
		ep0Fd:     ep0Fd,
		epInFd:    epInFd,
		profile:   profile,
		hidDesc:   buildHidClassDescriptor(uint16(len(profile.ReportDescriptor()))),
		tokenFile: tokenFile,
		verbose:   verbose,
		startTime: time.Now(),
		protocol:  1,
	}
}

func (h *hidEngine) openEpIn() {
	if h.ffsDir == "" {
		return
	}
	h.epInMu.Lock()
	defer h.epInMu.Unlock()
	if h.epInFd >= 0 {
		return
	}
	fd, err := syscall.Open(filepath.Join(h.ffsDir, "ep1"), syscall.O_RDWR, 0)
	if err != nil {
		log.Printf("[hid-ep1] open ep1 failed: %v", err)
		return
	}
	h.epInFd = fd
}

func (h *hidEngine) closeEpIn() {
	if h.ffsDir == "" {
		return
	}
	// If sendReports() is blocked inside rawBulkWriteTracked(ep1), wake it via SIGUSR1 first
	deadline := time.Now().Add(400 * time.Millisecond)
	for !h.epInMu.TryLock() {
		if tid := h.epInTid.Load(); tid > 0 {
			kickThread(int(tid))
		}
		if time.Now().After(deadline) {
			h.epInMu.Lock()
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if h.epInFd >= 0 {
		_ = syscall.Close(h.epInFd)
		h.epInFd = -1
	}
	h.epInMu.Unlock()
}

func (h *hidEngine) runEp0Loop() {
	defer h.wakeLock.SetActive(false, "hid_ep0_exit")
	var evBuf [12]byte
	for !h.stopping.Load() {
		n, err := readEp0Event(h.ep0Fd, evBuf[:], &h.stopping)
		if err != nil {
			if h.stopping.Load() {
				return
			}
			if errors.Is(err, syscall.EAGAIN) {
				continue
			}
			log.Printf("[hid-ep0] read error: %v", err)
			return
		}
		if n < 12 {
			continue
		}
		evType := evBuf[8]
		switch evType {
		case ffsEventBind:
			log.Printf("[hid-ep0] FUNCTIONFS_BIND (%s)", h.profile.ModeName())
		case ffsEventUnbind:
			log.Printf("[hid-ep0] FUNCTIONFS_UNBIND")
			h.wakeLock.SetActive(false, "FUNCTIONFS_UNBIND")
			h.enabled.Store(false)
			h.closeEpIn()
		case ffsEventEnable:
			log.Printf("[hid-ep0] FUNCTIONFS_ENABLE (%s)", h.profile.ModeName())
			h.wakeLock.SetActive(true, "FUNCTIONFS_ENABLE")
			h.profile.Reset()
			h.ctrlMu.Lock()
			h.idleRate = 0
			h.protocol = 1
			h.ctrlMu.Unlock()
			h.openEpIn()
			h.enabled.Store(true)
		case ffsEventDisable:
			log.Printf("[hid-ep0] FUNCTIONFS_DISABLE")
			h.wakeLock.SetActive(false, "FUNCTIONFS_DISABLE")
			h.enabled.Store(false)
			h.closeEpIn()
		case ffsEventSuspend:
			if h.verbose {
				log.Printf("[hid-ep0] FUNCTIONFS_SUSPEND")
			}
			h.wakeLock.SetActive(false, "FUNCTIONFS_SUSPEND")
		case ffsEventResume:
			if h.verbose {
				log.Printf("[hid-ep0] FUNCTIONFS_RESUME")
			}
			h.wakeLock.SetActive(true, "FUNCTIONFS_RESUME")
		case ffsEventSetup:
			reqType := evBuf[0]
			req := evBuf[1]
			wValue := binary.LittleEndian.Uint16(evBuf[2:4])
			wIndex := binary.LittleEndian.Uint16(evBuf[4:6])
			wLength := binary.LittleEndian.Uint16(evBuf[6:8])
			h.handleSetup(reqType, req, wValue, wIndex, wLength)
		}
	}
}

func (h *hidEngine) stallEp0(reqType byte) {
	var dummy [1]byte
	if (reqType & 0x80) != 0 {
		_, _ = ep0SetupRead(h.ep0Fd, dummy[:])
	} else {
		_, _ = ep0SetupWrite(h.ep0Fd, dummy[:])
	}
}

func (h *hidEngine) writeEp0In(payload []byte, wLength uint16) {
	if len(payload) > int(wLength) {
		payload = payload[:wLength]
	}
	// Single write syscall submits the entire EP0 Control-IN data stage in FunctionFS.
	if _, err := ep0SetupWrite(h.ep0Fd, payload); err != nil && h.verbose {
		log.Printf("[hid-ep0] control IN write (%d bytes) error: %v", len(payload), err)
	}
}

func (h *hidEngine) handleSetup(reqType, req byte, wValue, wIndex, wLength uint16) {
	// 1. Standard Interface IN: GET_DESCRIPTOR (0x06) for HID (0x21) and HID Report (0x22)
	if reqType == 0x81 && req == usbReqGetDesc {
		descType := byte(wValue >> 8)
		switch descType {
		case hidDTHid:
			if h.verbose {
				log.Printf("[hid-ep0] GET_DESCRIPTOR(HID 0x21, iface=%d, len=%d)", wIndex, wLength)
			}
			h.writeEp0In(h.hidDesc, wLength)
			return
		case hidDTReport:
			rd := h.profile.ReportDescriptor()
			log.Printf("[hid-ep0] GET_DESCRIPTOR(HID_REPORT 0x22, iface=%d, reqLen=%d, descLen=%d)", wIndex, wLength, len(rd))
			h.writeEp0In(rd, wLength)
			return
		}
	}

	// 2. Class Interface IN (0xA1): GET_REPORT, GET_IDLE, GET_PROTOCOL
	if reqType == 0xA1 {
		switch req {
		case hidReqGetReport:
			reportType := byte(wValue >> 8)
			reportID := byte(wValue & 0xFF)
			if data, ok := h.profile.HandleGetReport(reportType, reportID, wLength); ok {
				if h.verbose || reportType == hidReportTypeFeature {
					log.Printf("[hid-ep0] GET_REPORT(type=%d id=0x%02x reqLen=%d -> %dB data=%x)", reportType, reportID, wLength, len(data), data)
				}
				h.writeEp0In(data, wLength)
				return
			}
		case hidReqGetIdle:
			h.ctrlMu.Lock()
			rate := h.idleRate
			h.ctrlMu.Unlock()
			h.writeEp0In([]byte{rate}, wLength)
			return
		case hidReqGetProto:
			h.ctrlMu.Lock()
			proto := h.protocol
			h.ctrlMu.Unlock()
			h.writeEp0In([]byte{proto}, wLength)
			return
		}
	}

	// 3. Class Interface OUT (0x21): SET_REPORT, SET_IDLE, SET_PROTOCOL
	if reqType == 0x21 {
		switch req {
		case hidReqSetReport:
			reportType := byte(wValue >> 8)
			reportID := byte(wValue & 0xFF)
			var data []byte
			if wLength > 0 {
				buf := make([]byte, wLength)
				n, err := ep0SetupRead(h.ep0Fd, buf)
				if err != nil {
					log.Printf("[hid-ep0] SET_REPORT(type=%d id=0x%02x len=%d) read err: %v", reportType, reportID, wLength, err)
					return
				}
				data = buf[:n]
			} else {
				_, _ = ep0SetupRead(h.ep0Fd, nil)
			}
			ok := h.profile.HandleSetReport(reportType, reportID, data)
			if h.verbose || reportType == hidReportTypeFeature {
				log.Printf("[hid-ep0] SET_REPORT(type=%d id=0x%02x len=%d ok=%v data=%x)", reportType, reportID, len(data), ok, data)
			}
			return
		case hidReqSetIdle:
			h.ctrlMu.Lock()
			h.idleRate = byte(wValue >> 8)
			h.ctrlMu.Unlock()
			_, _ = ep0SetupRead(h.ep0Fd, nil)
			if h.verbose {
				log.Printf("[hid-ep0] SET_IDLE(rate=%d id=0x%02x)", byte(wValue>>8), byte(wValue&0xFF))
			}
			return
		case hidReqSetProto:
			h.ctrlMu.Lock()
			h.protocol = byte(wValue & 0xFF)
			h.ctrlMu.Unlock()
			_, _ = ep0SetupRead(h.ep0Fd, nil)
			if h.verbose {
				log.Printf("[hid-ep0] SET_PROTOCOL(%d)", byte(wValue&0xFF))
			}
			return
		}
	}

	log.Printf("[hid-ep0] stalling unknown setup reqType=0x%02x req=0x%02x val=0x%04x idx=0x%04x len=%d",
		reqType, req, wValue, wIndex, wLength)
	h.stallEp0(reqType)
}

// sendReports writes one or more Interrupt IN reports directly to ep1 using non-retrying
// rawBulkWrite for zero latency and zero SIGURG retry corruption.
func (h *hidEngine) sendReports(pkts [][]byte) {
	if len(pkts) == 0 || h.stopping.Load() || !h.enabled.Load() {
		return
	}
	h.epInMu.Lock()
	defer h.epInMu.Unlock()
	for _, pkt := range pkts {
		if len(pkt) == 0 || h.stopping.Load() || !h.enabled.Load() {
			return
		}
		var err error
		if h.writeReportFn != nil {
			err = h.writeReportFn(pkt)
		} else {
			if h.epInFd < 0 {
				return
			}
			_, err = rawBulkWriteTracked(h.epInFd, pkt, &h.epInTid)
		}
		if err != nil {
			if h.verbose {
				log.Printf("[hid-ep1] interrupt write (%dB) err: %v", len(pkt), err)
			}
			return
		}
	}
}

func (h *hidEngine) loadExpectedToken() (string, error) {
	if h.tokenFile == "" {
		return "", errors.New("token file not configured")
	}
	raw, err := os.ReadFile(h.tokenFile)
	if err != nil {
		return "", err
	}
	tok := strings.TrimSpace(string(raw))
	if tok == "" {
		return "", errors.New("empty token file")
	}
	return tok, nil
}

func (h *hidEngine) verifyToken(supplied string) bool {
	expected, err := h.loadExpectedToken()
	if err != nil {
		log.Printf("[hid-tcp] token load failed: %v", err)
		return false
	}
	a := []byte(strings.TrimSpace(supplied))
	b := []byte(expected)
	return subtle.ConstantTimeCompare(a, b) == 1
}

func (h *hidEngine) serveConn(conn net.Conn) {
	defer conn.Close()

	if tc, ok := conn.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}

	// Authenticate handshake: "<token>\n" -> "OK\n"
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	br := bufio.NewReaderSize(conn, 4096)
	line, err := readBoundedLine(br, 512)
	if err != nil {
		return
	}
	if !h.verifyToken(line) {
		_, _ = conn.Write([]byte("ERR\n"))
		log.Printf("[hid-tcp] rejected unauthorized stream client %s", conn.RemoteAddr())
		return
	}
	if _, err := conn.Write([]byte("OK\n")); err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	// Single active controller: displace any stale previous client cleanly.
	h.clientMu.Lock()
	prev := h.activeConn
	h.activeConn = conn
	h.clientMu.Unlock()
	if prev != nil {
		_ = prev.Close()
	}

	log.Printf("[hid-tcp] authenticated stream client %s (mode=%s)", conn.RemoteAddr(), h.profile.ModeName())

	defer func() {
		h.clientMu.Lock()
		isActive := h.activeConn == conn
		if isActive {
			h.activeConn = nil
		}
		h.clientMu.Unlock()

		// Always emit an all-released zero-contact report when the active client disconnects
		// so the USB host never suffers stuck fingers or held clickpad buttons.
		if isActive && !h.stopping.Load() {
			ts := monotonicScanTime100us(h.startTime)
			h.sendReports(h.profile.ReleaseReports(ts))
		}
		log.Printf("[hid-tcp] disconnected stream client %s", conn.RemoteAddr())
	}()

	var raw [touchFrameSize]byte
	for !h.stopping.Load() {
		if _, err := io.ReadFull(br, raw[:]); err != nil {
			return
		}
		frame, err := parseTouchFrame(raw[:])
		if err != nil {
			if h.verbose {
				log.Printf("[hid-tcp] dropping malformed frame: %v", err)
			}
			continue
		}
		pkts := h.profile.EncodeFrame(frame)
		h.sendReports(pkts)
	}
}

func readBoundedLine(br *bufio.Reader, maxLen int) (string, error) {
	var out []byte
	for len(out) < maxLen {
		b, err := br.ReadByte()
		if err != nil {
			return "", err
		}
		if b == '\n' {
			return strings.TrimRight(string(out), "\r"), nil
		}
		out = append(out, b)
	}
	return "", errors.New("handshake line too long")
}

func (h *hidEngine) runStreamLoop(ln net.Listener) {
	for !h.stopping.Load() {
		conn, err := ln.Accept()
		if err != nil {
			if h.stopping.Load() || errors.Is(err, net.ErrClosed) {
				return
			}
			log.Printf("[hid-tcp] accept error: %v", err)
			continue
		}
		go h.serveConn(conn)
	}
}

func newHidProfile(mode string) (hidProfile, error) {
	switch strings.ToLower(strings.TrimSpace(mode)) {
	case "ptp":
		return newPtpProfile(), nil
	case "apple":
		return newAppleProfile(), nil
	default:
		return nil, fmt.Errorf("unsupported --hid-mode %q (expected ptp or apple)", mode)
	}
}

func runHidMode(mode, ffsDir, readyFile string, streamPort int, tokenFile string, verbose bool) {
	profile, err := newHidProfile(mode)
	if err != nil {
		log.Fatalf("%v", err)
	}
	if streamPort <= 0 || streamPort > 65535 {
		log.Fatalf("invalid --stream-port %d", streamPort)
	}
	if tokenFile == "" {
		log.Fatalf("--token-file is required in --hid-mode")
	}
	if rawTok, err := os.ReadFile(tokenFile); err != nil || strings.TrimSpace(string(rawTok)) == "" {
		log.Fatalf("cannot read valid RPC token from %s: %v", tokenFile, err)
	}

	hardenProcess()
	hidWL := newUSBWakeLock(hidWakeLockName)
	defer hidWL.Close()

	ep0Path := filepath.Join(ffsDir, "ep0")
	ep0Fd, err := syscall.Open(ep0Path, syscall.O_RDWR, 0)
	if err != nil {
		log.Fatalf("open %s: %v", ep0Path, err)
	}
	defer syscall.Close(ep0Fd)

	rd := profile.ReportDescriptor()
	descs := buildHidDescriptors(uint16(len(rd)))
	if err := writeAll(ep0Fd, descs); err != nil {
		log.Fatalf("write HID descriptors to ep0 (%d bytes): %v", len(descs), err)
	}
	strs := buildHidStrings(profile.InterfaceString())
	if err := writeAll(ep0Fd, strs); err != nil {
		log.Fatalf("write HID strings to ep0 (%d bytes): %v", len(strs), err)
	}
	if err := setEp0NonBlock(ep0Fd); err != nil {
		log.Fatalf("set O_NONBLOCK on %s: %v", ep0Path, err)
	}

	// Do NOT open ep1 before FUNCTIONFS_ENABLE; close immediately on FUNCTIONFS_DISABLE/UNBIND
	// to prevent Linux f_fs.c functionfs_unbind() gi->lock deadlocks in composite mode.
	usr1Ch := make(chan os.Signal, 4)
	signal.Notify(usr1Ch, syscall.SIGUSR1)
	go func() {
		for range usr1Ch {
		}
	}()

	listenAddr := fmt.Sprintf("127.0.0.1:%d", streamPort)
	ln, err := net.Listen("tcp", listenAddr)
	if err != nil {
		log.Fatalf("listen %s: %v", listenAddr, err)
	}
	defer ln.Close()

	eng := newHidEngine(ep0Fd, -1, profile, tokenFile, verbose)
	eng.ffsDir = ffsDir
	eng.wakeLock = hidWL

	log.Printf("GhostPort v1.2.1 Precision HID Engine ready (mode=%s, dynamic ep1, reportDesc=%dB, polling=1000Hz, stream=%s)",
		profile.ModeName(), len(rd), listenAddr)
	if readyFile != "" {
		_ = os.WriteFile(readyFile, []byte("READY\n"), 0600)
	}

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	go eng.runEp0Loop()
	go eng.runStreamLoop(ln)

	sig := <-sigCh
	log.Printf("Received signal %v; shutting down GhostPort HID engine (%s)...", sig, profile.ModeName())
	eng.stopping.Store(true)
	eng.enabled.Store(false)
	eng.closeEpIn()
	_ = ln.Close()
	if readyFile != "" {
		_ = os.Remove(readyFile)
	}
	_ = syscall.Close(ep0Fd)
	hidWL.Close()
	os.Exit(0)
}
