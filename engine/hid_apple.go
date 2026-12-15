package main

import (
	"encoding/binary"
	"sync"
	"time"
)

// ==================== Apple Magic Trackpad 2 USB (0x05AC:0x0265) ====================
//
// Implements the exact native macOS AppleMultitouchTrackpadHIDEventDriver /
// AppleMultitouchDevice (parser-type=1000) protocol:
//   - HID Report Descriptor exposing Mouse (0x01/0x02), Touch Pad (0x0D/0x05),
//     Apple Vendor Multitouch (0xFF00/0x0C), and full-length Feature Reports (up to 74B).
//   - Two-step 0x01 Feature register query state machine:
//       SET_REPORT(Feature, 0x01, [0x01, reg]) -> GET_REPORT(Feature, 0x01) -> [0x01, reg, 0x00, lenLo, lenHi]
//       GET_REPORT(Feature, reg) -> exact Apple sensor descriptor (0xDB, 0xD1, 0xD3, 0xD0, 0xA1, 0xD9, 0x7F, 0xC8, 0x02)
//   - Exact MAGIC_TRACKPAD_INPUT_REPORT (12-byte header with TouchActive, 0x31 MT ID,
//     millisecond timestamp_buffer[3]) + N * 9-byte finger records with proper
//     kTouchStateStart(3) -> kTouchStateActive(4) -> kTouchStateStop(7) -> kTouchStateInactive(0) transitions.

const (
	appleReportIDFeatureSel = 0x01 // Two-step Feature register length selector
	appleReportIDTouch      = 0x02 // Primary USB Input Report (12+9*N MT or 8B Mouse fallback) & MT enable Feature
	appleReportIDVendor3F   = 0x3F // Digitizer Touch Pad Collection Input Report
	appleReportIDVendor44   = 0x44 // Apple Vendor Multitouch Collection Input Report

	// Magic Trackpad 2 physical surface dimensions (0.01 mm units: 156.00 mm x 110.40 mm)
	applePhysicalWidth  = 0x3CF0 // 15600 (156.00 mm)
	applePhysicalHeight = 0x2B20 // 11040 (110.40 mm)

	// Logical touch sensor span matching AppleMultitouchDevice parser-type=1000 (VoodooInput MT2_MAX_X/Y)
	appleMT2MaxX = 8134 // signed X range: -4067 .. +4067
	appleMT2MaxY = 5206 // signed Y range: -2603 .. +2603 (+Y is top)

	// Apple MT2 finger state machine (3-bit field in tdata[3] bits 5..7)
	appleTouchStateInactive = 0x0
	appleTouchStateStart    = 0x3 // MT2_TOUCH_STATE_BIT_NEAR | MT2_TOUCH_STATE_BIT_TRANSITION
	appleTouchStateActive   = 0x4 // MT2_TOUCH_STATE_BIT_CONTACT
	appleTouchStateStop     = 0x7 // CONTACT | NEAR | TRANSITION

	// Apple MT2 finger type (3-bit field in tdata[3] bits 2..4)
	appleFingerTypeUndefined = 0x0
	appleFingerTypeIndex     = 0x2 // kMT2FingerTypeIndexFinger

	appleMTHeaderSize  = 12
	appleMTFingerSize  = 9
	appleMouseSize     = 8 // ReportID(0x02) + buttons(1) + dx(1) + dy(1) + 4 reserved bytes
	appleNeutralOrient = 4 // pi/2 in 3-bit Angle field (tdata[8] bits 5..7)
)

var appleTrackpad2ReportDescriptor = buildAppleReportDescriptor()

func buildAppleReportDescriptor() []byte {
	return []byte{
		// Top-Level Collection 1: Standard Mouse Fallback (Report ID 0x02, 8 bytes)
		0x05, 0x01, // Usage Page (Generic Desktop)
		0x09, 0x02, // Usage (Mouse)
		0xA1, 0x01, // Collection (Application)
		0x09, 0x01, //   Usage (Pointer)
		0xA1, 0x00, //   Collection (Physical)
		0x05, 0x09, //     Usage Page (Button)
		0x19, 0x01, //     Usage Minimum (1)
		0x29, 0x03, //     Usage Maximum (3)
		0x15, 0x00, //     Logical Minimum (0)
		0x25, 0x01, //     Logical Maximum (1)
		0x85, appleReportIDTouch, // Report ID (0x02)
		0x95, 0x03, //     Report Count (3)
		0x75, 0x01, //     Report Size (1)
		0x81, 0x02, //     Input (Data,Var,Abs)
		0x95, 0x01, //     Report Count (1)
		0x75, 0x05, //     Report Size (5)
		0x81, 0x01, //     Input (Const,Array,Abs)
		0x05, 0x01, //     Usage Page (Generic Desktop)
		0x09, 0x30, //     Usage (X)
		0x09, 0x31, //     Usage (Y)
		0x15, 0x81, //     Logical Minimum (-127)
		0x25, 0x7F, //     Logical Maximum (127)
		0x75, 0x08, //     Report Size (8)
		0x95, 0x02, //     Report Count (2)
		0x81, 0x06, //     Input (Data,Var,Rel)
		0x95, 0x04, //     Report Count (4)
		0x75, 0x08, //     Report Size (8)
		0x81, 0x01, //     Input (Const,Array,Abs)
		0xC0, //   End Collection (Physical)
		0xC0, // End Collection (Mouse Application)

		// Top-Level Collection 2: Digitizer Touch Pad (0x0D / 0x05)
		0x05, 0x0D, // Usage Page (Digitizers)
		0x09, 0x05, // Usage (Touch Pad)
		0xA1, 0x01, // Collection (Application)
		0x06, 0x00, 0xFF, // Usage Page (Vendor Defined 0xFF00)
		0x09, 0x0C, //   Usage (0x0C)
		0x15, 0x00, //   Logical Minimum (0)
		0x26, 0xFF, 0x00, // Logical Maximum (255)
		0x75, 0x08, //   Report Size (8)
		0x95, 0x10, //   Report Count (16)
		0x85, appleReportIDVendor3F, // Report ID (0x3F)
		0x81, 0x22, //   Input (Data,Var,Abs,NoPref)
		0xC0, // End Collection (Touch Pad Application)

		// Top-Level Collection 3: Apple Vendor Multitouch (0xFF00 / 0x0C)
		// Declares 63-byte Input (MaxInputReportSize=64 matching USB Interrupt IN wMaxPacketSize=64)
		// and exact Apple Feature Report lengths (MaxFeatureReportSize=74 for 0xDB bundle).
		0x06, 0x00, 0xFF, // Usage Page (Vendor Defined 0xFF00)
		0x09, 0x0C, // Usage (0x0C)
		0xA1, 0x01, // Collection (Application)
		0x06, 0x00, 0xFF, // Usage Page (Vendor Defined 0xFF00)
		0x15, 0x00, //   Logical Minimum (0)
		0x26, 0xFF, 0x00, // Logical Maximum (255)
		0x75, 0x08, //   Report Size (8)

		// Input Report 0x44 (ensures MaxInputReportSize = 64 bytes on USB Interrupt IN)
		0x85, appleReportIDVendor44, // Report ID (0x44)
		0x09, 0x0C, //   Usage (0x0C)
		0x95, 0x3F, //   Report Count (63)
		0x81, 0x00, //   Input (Data,Array,Abs)

		// Feature Report 0x01 (Register length query selector)
		0x85, appleReportIDFeatureSel, // Report ID (0x01)
		0x09, 0x0C,
		0x95, 0x10, //   Report Count (16)
		0xB1, 0x02, //   Feature (Data,Var,Abs)

		// Feature Report 0x02 (Multitouch Enable: [0x02, 0x01])
		0x85, 0x02,
		0x09, 0x0C,
		0x95, 0x01,
		0xB1, 0x02,

		// Feature Report 0xDB (Full 73-byte Sensor Info Bundle + 1B ID = 74B)
		0x85, 0xDB,
		0x09, 0x0C,
		0x95, 0x49, //   Report Count (73 = 0x49)
		0xB1, 0x02,

		// Feature Report 0xD1 (Sensor Family ID)
		0x85, 0xD1,
		0x09, 0x0C,
		0x95, 0x01,
		0xB1, 0x02,

		// Feature Report 0xD3 (Sensor Rows/Columns Info)
		0x85, 0xD3,
		0x09, 0x0C,
		0x95, 0x0C,
		0xB1, 0x02,

		// Feature Report 0xD0 (Sensor Region Descriptor)
		0x85, 0xD0,
		0x09, 0x0C,
		0x95, 0x0F,
		0xB1, 0x02,

		// Feature Report 0xA1 (Sensor Region Param)
		0x85, 0xA1,
		0x09, 0x0C,
		0x95, 0x06,
		0xB1, 0x02,

		// Feature Report 0xD9 (Sensor Surface Descriptor)
		0x85, 0xD9,
		0x09, 0x0C,
		0x95, 0x10,
		0xB1, 0x02,

		// Feature Report 0x7F (Status / Baseline)
		0x85, 0x7F,
		0x09, 0x0C,
		0x95, 0x04,
		0xB1, 0x02,

		// Feature Report 0xC8 (Capability Flag)
		0x85, 0xC8,
		0x09, 0x0C,
		0x95, 0x01,
		0xB1, 0x02,
		0xC0, // End Collection (Apple Vendor Application)
	}
}

// scaleAppleX maps normalized 0..4095 X into Magic Trackpad 2 signed 13-bit range [-4067..+4067].
func scaleAppleX(x uint16) int16 {
	xc := int32(clampU16(x, hidMaxCoord))
	scaled := (xc * appleMT2MaxX) / hidMaxCoord
	return int16(scaled - (appleMT2MaxX / 2))
}

// scaleAppleY maps normalized 0..4095 Y (0=top, 4095=bottom) into Magic Trackpad 2
// signed 13-bit range [-2603..+2603] where +Y is top (matching macOS AppleMultitouchDevice).
func scaleAppleY(y uint16) int16 {
	yc := int32(clampU16(y, hidMaxCoord))
	scaled := (yc * appleMT2MaxY) / hidMaxCoord
	return int16(-1 * (scaled - (appleMT2MaxY / 2)))
}

func putAppleTimestamp(dst []byte, milliTs uint32) {
	dst[0] = byte((milliTs << 3) | 0x04)
	dst[1] = byte((milliTs >> 5) & 0xFF)
	dst[2] = byte((milliTs >> 13) & 0xFF)
}

func packAppleFinger(dst []byte, x, y int16, fingerType, state, major, minor, size, pressure, touchID uint8) {
	ux := uint32(x) & 0x1FFF
	uy := uint32(y) & 0x1FFF
	dst[0] = byte(ux & 0xFF)
	dst[1] = byte(((ux >> 8) & 0x1F) | ((uy & 0x07) << 5))
	dst[2] = byte((uy >> 3) & 0xFF)
	dst[3] = byte((uy>>11)&0x03) | ((fingerType & 0x07) << 2) | ((state & 0x07) << 5)
	dst[4] = major
	dst[5] = minor
	dst[6] = size
	dst[7] = pressure
	dst[8] = byte((appleNeutralOrient << 5) | (touchID & 0x0F))
}

// encodeAppleTrackpad2Report encodes a single MAGIC_TRACKPAD_INPUT_REPORT (12 + 9*N bytes).
// Used directly by unit tests and stateless callers.
func encodeAppleTrackpad2Report(frame TouchFrame) []byte {
	n := 0
	var buttons byte
	anyActive := false
	if frame.FrameType != touchFrameRelease {
		if (frame.Buttons & 0x03) != 0 {
			buttons = 1
			anyActive = true
		}
		if frame.FrameType == touchFrameMultitouch {
			n = int(frame.ContactCount)
			if n > touchMaxContacts {
				n = touchMaxContacts
			}
			for i := 0; i < n; i++ {
				if frame.Contacts[i].TipDown {
					anyActive = true
				}
			}
		}
	}

	buf := make([]byte, appleMTHeaderSize+n*appleMTFingerSize)
	buf[0] = appleReportIDTouch
	buf[1] = buttons
	if anyActive {
		buf[7] = 0x03
	} else {
		buf[7] = 0x02
	}
	buf[8] = 0x31 // Apple Magic Trackpad 2 multitouch sub-report tag
	putAppleTimestamp(buf[9:12], uint32(frame.ScanTime)/10)

	for i := 0; i < n; i++ {
		c := frame.Contacts[i]
		tdata := buf[appleMTHeaderSize+i*appleMTFingerSize : appleMTHeaderSize+(i+1)*appleMTFingerSize]
		ax := scaleAppleX(c.X)
		ay := scaleAppleY(c.Y)
		id1 := (c.ID % 15) + 1
		if c.TipDown || buttons != 0 {
			p := byte(5)
			if buttons != 0 {
				p = 120
			}
			packAppleFinger(tdata, ax, ay, appleFingerTypeIndex, appleTouchStateActive, 20, 20, 10, p, id1)
		} else {
			packAppleFinger(tdata, ax, ay, appleFingerTypeIndex, appleTouchStateStop, 0, 0, 0, 0, id1)
		}
	}
	return buf
}

// encodeAppleFallbackMouseReport builds an 8-byte Report ID 0x02 relative mouse report
// used before macOS enables Apple Multitouch via Feature Report 0x02.
func encodeAppleFallbackMouseReport(frame TouchFrame) []byte {
	buf := make([]byte, appleMouseSize)
	buf[0] = appleReportIDTouch
	if frame.FrameType == touchFrameRelease {
		return buf
	}
	buf[1] = frame.Buttons & 0x07
	buf[2] = byte(clampI8(frame.MouseDX, -127, 127))
	buf[3] = byte(clampI8(frame.MouseDY, -127, 127))
	return buf
}

// ==================== Apple Magic Trackpad 2 Feature Register Payloads ====================

func buildAppleFeatureD1() []byte {
	// Family ID = 0x81 (Apple Magic Trackpad 2)
	return []byte{0xD1, 0x81}
}

func buildAppleFeatureD3() []byte {
	// Sensor Rows = 0x16 (22), Sensor Columns = 0x1E (30)
	return []byte{0xD3, 0x01, 0x16, 0x1E, 0x03, 0x95, 0x00, 0x14, 0x1E, 0x62, 0x05, 0x00, 0x00}
}

func buildAppleFeatureD0() []byte {
	// Sensor Region Descriptor (15 bytes payload)
	return []byte{0xD0, 0x02, 0x01, 0x00, 0x14, 0x01, 0x00, 0x1E, 0x00, 0x02, 0x14, 0x02, 0x01, 0x0E, 0x02, 0x00}
}

func buildAppleFeatureA1() []byte {
	// Sensor Region Param (6 bytes payload)
	return []byte{0xA1, 0x00, 0x00, 0x05, 0x00, 0xFC, 0x01}
}

func buildAppleFeatureD9() []byte {
	// Sensor Surface Descriptor (16 bytes payload: 156.00 mm x 110.40 mm)
	out := []byte{
		0xD9,
		0x00, 0x00, 0x00, 0x00,
		0x00, 0x00, 0x00, 0x00,
		0x44, 0xE3, 0x52, 0xFF, 0xBD, 0x1E, 0xE4, 0x26,
	}
	binary.LittleEndian.PutUint16(out[1:3], applePhysicalWidth)
	binary.LittleEndian.PutUint16(out[5:7], applePhysicalHeight)
	return out
}

func buildAppleFeature7F() []byte {
	return []byte{0x7F, 0x00, 0x00, 0x00, 0x00}
}

func buildAppleFeatureC8() []byte {
	return []byte{0xC8, 0x08}
}

func buildAppleFeatureDB() []byte {
	// Full 74-byte Apple Multitouch Sensor Info Bundle (0xDB + 0x49 = 73 payload bytes)
	d1 := buildAppleFeatureD1()
	d3 := buildAppleFeatureD3()
	d0 := buildAppleFeatureD0()
	a1 := buildAppleFeatureA1()
	d9 := buildAppleFeatureD9()
	r7f := buildAppleFeature7F()

	out := make([]byte, 0, 74)
	out = append(out, 0xDB, 0x01)
	for _, entry := range [][]byte{d1, d3, d0, a1, d9, r7f} {
		out = append(out, byte(len(entry)&0xFF), byte((len(entry)>>8)&0xFF))
		out = append(out, entry...)
	}
	return out
}

func buildAppleSelectorReply(reg byte) []byte {
	switch reg {
	case 0xDB:
		return []byte{0x01, 0xDB, 0x00, 0x49, 0x00}
	case 0xD1:
		return []byte{0x01, 0xD1, 0x00, 0x01, 0x00}
	case 0xD3:
		return []byte{0x01, 0xD3, 0x00, 0x0C, 0x00}
	case 0xD0:
		return []byte{0x01, 0xD0, 0x00, 0x0F, 0x00}
	case 0xA1:
		return []byte{0x01, 0xA1, 0x00, 0x06, 0x00}
	case 0xD9:
		return []byte{0x01, 0xD9, 0x00, 0x10, 0x00}
	case 0x7F:
		return []byte{0x01, 0x7F, 0x00, 0x04, 0x00}
	case 0xC8:
		return []byte{0x01, 0xC8, 0x00, 0x01, 0x00}
	default:
		return []byte{0x01, reg, 0x00, 0x01, 0x00}
	}
}

// ==================== Apple Magic Trackpad 2 Profile & Stateful Encoder ====================

type appleProfile struct {
	mu                   sync.Mutex
	mtEnabled            bool
	selectedReg          byte
	touchActive          [16]bool
	syntheticRightActive bool
	startTime            time.Time
	lastMilliTs          uint32
	fallback             mouseDeltaFallback
}

func newAppleProfile() *appleProfile {
	return &appleProfile{startTime: time.Now()}
}

func (a *appleProfile) ModeName() string { return "apple" }
func (a *appleProfile) InterfaceString() string {
	return "GhostPort Magic Trackpad"
}
func (a *appleProfile) ReportDescriptor() []byte { return appleTrackpad2ReportDescriptor }

func (a *appleProfile) Reset() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.mtEnabled = false
	a.selectedReg = 0
	a.touchActive = [16]bool{}
	a.syntheticRightActive = false
	a.startTime = time.Now()
	a.lastMilliTs = 0
	a.fallback.Reset()
}

func (a *appleProfile) nextMilliTsLocked() uint32 {
	ms := uint32(time.Since(a.startTime).Milliseconds())
	if ms <= a.lastMilliTs {
		ms = a.lastMilliTs + 1
	}
	a.lastMilliTs = ms
	return ms
}

func (a *appleProfile) HandleGetReport(reportType, reportID byte, wLength uint16) ([]byte, bool) {
	a.mu.Lock()
	mtOn := a.mtEnabled
	sel := a.selectedReg
	a.mu.Unlock()

	switch reportType {
	case hidReportTypeFeature:
		switch reportID {
		case 0x00:
			return []byte{0x00, 0x01}, true
		case 0x01:
			return buildAppleSelectorReply(sel), true
		case 0x02:
			if mtOn {
				return []byte{0x02, 0x01}, true
			}
			return []byte{0x02, 0x00}, true
		case 0xDB:
			return buildAppleFeatureDB(), true
		case 0xD1:
			return buildAppleFeatureD1(), true
		case 0xD3:
			return buildAppleFeatureD3(), true
		case 0xD0:
			return buildAppleFeatureD0(), true
		case 0xA1:
			return buildAppleFeatureA1(), true
		case 0xD9:
			return buildAppleFeatureD9(), true
		case 0x7F:
			return buildAppleFeature7F(), true
		case 0xC8:
			return buildAppleFeatureC8(), true
		case 0xF1:
			return []byte{0xF1, 0x01, 0x00, 0x00}, true
		default:
			sz := int(wLength)
			if sz <= 0 {
				sz = 2
			}
			if sz > 16 {
				sz = 16
			}
			out := make([]byte, sz)
			out[0] = reportID
			return out, true
		}
	case hidReportTypeInput:
		switch reportID {
		case appleReportIDTouch:
			if mtOn {
				return encodeAppleTrackpad2Report(TouchFrame{FrameType: touchFrameRelease}), true
			}
			return encodeAppleFallbackMouseReport(TouchFrame{FrameType: touchFrameRelease}), true
		case appleReportIDVendor44:
			out := make([]byte, 64)
			out[0] = reportID
			return out, true
		case appleReportIDVendor3F:
			out := make([]byte, 17)
			out[0] = reportID
			return out, true
		}
	}
	return nil, false
}

func (a *appleProfile) HandleSetReport(reportType, reportID byte, data []byte) bool {
	if reportType != hidReportTypeFeature {
		return true
	}
	var val byte
	if len(data) >= 2 {
		val = data[1]
	} else if len(data) == 1 {
		val = data[0]
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	switch reportID {
	case 0x01:
		a.selectedReg = val
		return true
	case 0x02:
		a.mtEnabled = val != 0
		a.touchActive = [16]bool{}
		a.syntheticRightActive = false
		a.fallback.Reset()
		return true
	case 0xF1:
		if val != 0 {
			a.mtEnabled = true
			a.touchActive = [16]bool{}
			a.syntheticRightActive = false
			a.fallback.Reset()
		}
		return true
	default:
		return true
	}
}

func (a *appleProfile) EncodeFrame(frame TouchFrame) [][]byte {
	a.mu.Lock()
	defer a.mu.Unlock()

	if frame.FrameType == touchFrameRelease {
		return a.releaseLocked()
	}

	if frame.FrameType == touchFrameMouse {
		if a.mtEnabled {
			return a.encodeButtonOnlyLocked(frame.Buttons)
		}
		return [][]byte{encodeAppleFallbackMouseReport(frame)}
	}

	if a.mtEnabled {
		return a.encodeMultitouchLocked(frame)
	}

	// Before macOS sends SET_REPORT(0x02, [0x02, 0x01]), send a valid Report ID 0x02
	// fallback packet so AppleMultitouchTrackpadHIDEventDriver wakes up ("Input Report")
	// and initiates the 0x01 sensor query + 0x02 MT activation handshake immediately.
	dx, dy := a.fallback.Update(frame)
	return [][]byte{encodeAppleFallbackMouseReport(TouchFrame{
		FrameType: touchFrameMouse,
		Buttons:   frame.Buttons & 0x07,
		MouseDX:   dx,
		MouseDY:   dy,
	})}
}

func (a *appleProfile) encodeButtonOnlyLocked(buttons byte) [][]byte {
	btn := buttons & 0x01
	ms := a.nextMilliTsLocked()
	// Right-click button (bit 1) maps to a native 2-finger clickpad press at center in Apple MT mode.
	if (buttons & 0x02) != 0 {
		var out [][]byte
		if !a.syntheticRightActive {
			lead := make([]byte, appleMTHeaderSize+2*appleMTFingerSize)
			lead[0] = appleReportIDTouch
			lead[1] = 0
			lead[7] = 0x03
			lead[8] = 0x31
			putAppleTimestamp(lead[9:12], ms)
			packAppleFinger(lead[12:21], -400, 0, appleFingerTypeIndex, appleTouchStateStart, 20, 20, 10, 5, 1)
			packAppleFinger(lead[21:30], 400, 0, appleFingerTypeIndex, appleTouchStateStart, 20, 20, 10, 5, 2)
			out = append(out, lead)
			ms += 4
			a.lastMilliTs = ms
			a.syntheticRightActive = true
			a.touchActive[0] = true
			a.touchActive[1] = true
		}
		buf := make([]byte, appleMTHeaderSize+2*appleMTFingerSize)
		buf[0] = appleReportIDTouch
		buf[1] = 1
		buf[7] = 0x03
		buf[8] = 0x31
		putAppleTimestamp(buf[9:12], ms)
		packAppleFinger(buf[12:21], -400, 0, appleFingerTypeIndex, appleTouchStateActive, 20, 20, 10, 120, 1)
		packAppleFinger(buf[21:30], 400, 0, appleFingerTypeIndex, appleTouchStateActive, 20, 20, 10, 120, 2)
		out = append(out, buf)
		return out
	}
	if a.syntheticRightActive {
		a.syntheticRightActive = false
		a.touchActive = [16]bool{}
		pkt1 := make([]byte, appleMTHeaderSize+2*appleMTFingerSize)
		pkt1[0] = appleReportIDTouch
		pkt1[1] = btn
		pkt1[7] = 0x02
		pkt1[8] = 0x31
		putAppleTimestamp(pkt1[9:12], ms)
		packAppleFinger(pkt1[12:21], -400, 0, appleFingerTypeIndex, appleTouchStateStop, 0, 0, 0, 0, 1)
		packAppleFinger(pkt1[21:30], 400, 0, appleFingerTypeIndex, appleTouchStateStop, 0, 0, 0, 0, 2)

		ms2 := ms + 10
		a.lastMilliTs = ms2
		pkt2 := make([]byte, len(pkt1))
		copy(pkt2, pkt1)
		putAppleTimestamp(pkt2[9:12], ms2)
		pkt2[12+3] &= 0x03
		pkt2[21+3] &= 0x03

		ms3 := ms2 + 10
		a.lastMilliTs = ms3
		pkt3 := make([]byte, appleMTHeaderSize)
		pkt3[0] = appleReportIDTouch
		pkt3[1] = btn
		if btn != 0 {
			pkt3[7] = 0x03
		} else {
			pkt3[7] = 0x02
		}
		pkt3[8] = 0x31
		putAppleTimestamp(pkt3[9:12], ms3)
		return [][]byte{pkt1, pkt2, pkt3}
	}
	buf := make([]byte, appleMTHeaderSize)
	buf[0] = appleReportIDTouch
	buf[1] = btn
	if btn != 0 {
		buf[7] = 0x03
	} else {
		buf[7] = 0x02
	}
	buf[8] = 0x31
	putAppleTimestamp(buf[9:12], ms)
	return [][]byte{buf}
}

func (a *appleProfile) encodeMultitouchLocked(frame TouchFrame) [][]byte {
	a.syntheticRightActive = false
	n := int(frame.ContactCount)
	if n > touchMaxContacts {
		n = touchMaxContacts
	}
	// Both bit 0 (1-finger left clickpad) and bit 1 (2-finger right clickpad) actuate
	// Apple Magic Trackpad 2's unified physical clickpad switch (buf[1] = 1).
	btn := byte(0)
	if (frame.Buttons & 0x03) != 0 {
		btn = 1
	}
	inputActive := btn != 0

	// If a physical clickpad press arrives while any touching finger has not yet transitioned
	// through kTouchStateStart (e.g. second finger briefly lifted during a 2-finger tap),
	// emit a clean lead-in Start/Active contact frame (btn=0, p=5) 4ms before the click frame.
	var out [][]byte
	if btn != 0 && n > 0 {
		needLead := false
		for i := 0; i < n; i++ {
			c := frame.Contacts[i]
			tid := int(c.ID % 15)
			if !a.touchActive[tid] {
				needLead = true
				break
			}
		}
		if needLead {
			leadMs := a.nextMilliTsLocked()
			lead := make([]byte, appleMTHeaderSize+n*appleMTFingerSize)
			lead[0] = appleReportIDTouch
			lead[1] = 0
			lead[7] = 0x03
			lead[8] = 0x31
			putAppleTimestamp(lead[9:12], leadMs)
			for i := 0; i < n; i++ {
				c := frame.Contacts[i]
				tid := int(c.ID % 15)
				state := byte(appleTouchStateActive)
				if !a.touchActive[tid] {
					state = appleTouchStateStart
					a.touchActive[tid] = true
				}
				ax := scaleAppleX(c.X)
				ay := scaleAppleY(c.Y)
				tdata := lead[appleMTHeaderSize+i*appleMTFingerSize : appleMTHeaderSize+(i+1)*appleMTFingerSize]
				packAppleFinger(tdata, ax, ay, appleFingerTypeIndex, state, 20, 20, 10, 5, byte(tid+1))
			}
			out = append(out, lead)
			a.lastMilliTs = leadMs + 3 // nextMilliTsLocked() below produces leadMs + 4
		}
	}

	ms := a.nextMilliTsLocked()
	buf := make([]byte, appleMTHeaderSize+n*appleMTFingerSize)
	buf[0] = appleReportIDTouch
	buf[1] = btn
	buf[8] = 0x31
	putAppleTimestamp(buf[9:12], ms)

	for i := 0; i < n; i++ {
		c := frame.Contacts[i]
		tid := int(c.ID % 15)
		active := c.TipDown || btn != 0
		if active {
			inputActive = true
		}

		var state byte
		var major, minor, size, pressure byte
		if !active {
			state = appleTouchStateStop
			a.touchActive[tid] = false
		} else {
			if a.touchActive[tid] {
				state = appleTouchStateActive
			} else {
				state = appleTouchStateStart
			}
			a.touchActive[tid] = true
			major = 20
			minor = 20
			size = 10
			// Normal capacitive touch must stay at VoodooInput baseline pressure=5;
			// Android screens report pressure=1.0 (255), which triggers macOS Force Touch
			// palm/press suppression and cancels 2-finger scroll if forwarded above ~30.
			pressure = 5
			if btn != 0 {
				pressure = 120
			}
		}

		ax := scaleAppleX(c.X)
		ay := scaleAppleY(c.Y)
		tdata := buf[appleMTHeaderSize+i*appleMTFingerSize : appleMTHeaderSize+(i+1)*appleMTFingerSize]
		packAppleFinger(tdata, ax, ay, appleFingerTypeIndex, state, major, minor, size, pressure, byte(tid+1))
	}

	if inputActive {
		buf[7] = 0x03
		out = append(out, buf)
		return out
	}

	// All fingers lifted: emit exact VoodooInput 3-step Apple lift-off sequence so macOS
	// cleanly commits tap-to-click, drag release, and inertial scroll handoff.
	buf[7] = 0x02
	a.touchActive = [16]bool{}

	// Packet 2: Finger = Undefined, State = Inactive (ts + 10ms)
	ms2 := ms + 10
	a.lastMilliTs = ms2
	pkt2 := make([]byte, len(buf))
	copy(pkt2, buf)
	putAppleTimestamp(pkt2[9:12], ms2)
	for i := 0; i < n; i++ {
		off := appleMTHeaderSize + i*appleMTFingerSize
		pkt2[off+3] &= 0x03 // Finger=0 (Undefined), State=0 (Inactive)
		pkt2[off+4] = 0
		pkt2[off+5] = 0
		pkt2[off+6] = 0
		pkt2[off+7] = 0
	}

	// Packet 3: 12-byte header-only idle frame (ts + 20ms)
	ms3 := ms2 + 10
	a.lastMilliTs = ms3
	pkt3 := make([]byte, appleMTHeaderSize)
	pkt3[0] = appleReportIDTouch
	pkt3[7] = 0x02
	pkt3[8] = 0x31
	putAppleTimestamp(pkt3[9:12], ms3)

	return append(out, buf, pkt2, pkt3)
}

func (a *appleProfile) ReleaseReports(scanTime uint16) [][]byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.releaseLocked()
}

func (a *appleProfile) releaseLocked() [][]byte {
	a.touchActive = [16]bool{}
	a.syntheticRightActive = false
	a.fallback.Reset()
	if a.mtEnabled {
		ms := a.nextMilliTsLocked()
		pkt := make([]byte, appleMTHeaderSize)
		pkt[0] = appleReportIDTouch
		pkt[7] = 0x02
		pkt[8] = 0x31
		putAppleTimestamp(pkt[9:12], ms)
		return [][]byte{pkt}
	}
	return [][]byte{encodeAppleFallbackMouseReport(TouchFrame{FrameType: touchFrameRelease})}
}
