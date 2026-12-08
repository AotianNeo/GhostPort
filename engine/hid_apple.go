package main

import (
	"encoding/binary"
	"sync"
)

// ==================== Apple Magic Trackpad 2 USB (0x05AC:0x0265) ====================

const (
	appleReportIDTouch    = 0x02 // TRACKPAD2_USB_REPORT_ID (hid-magicmouse.c) + Fallback Mouse
	appleReportIDVendor44 = 0x44 // Apple Vendor Multitouch Input Collection
	appleReportIDVendor31 = 0x31 // Apple Magic Trackpad 2 Multitouch Input Collection

	// Physical sensor coordinate bounds from Linux drivers/hid/hid-magicmouse.c
	appleXMin = -3678
	appleXMax = 3934
	appleYMin = -2478
	appleYMax = 2587

	// Apple Type-5 finger states packed into tdata[3] bits 5..7:
	//   touching (4 << 5 = 0x80) -> (tdata[3] & 0xC0) == 0x80 -> down = true
	//   lifted   (7 << 5 = 0xE0) -> (tdata[3] & 0xC0) == 0xC0 -> down = false
	appleFingerTouching = 4
	appleFingerLifted   = 7

	appleMTHeaderSize  = 12
	appleMTFingerSize  = 9
	appleMouseSize     = 5
	appleNeutralOrient = 4 // (tdata[8] >> 5) - 4 == 0
)

var appleTrackpad2ReportDescriptor = buildAppleReportDescriptor()

func buildAppleReportDescriptor() []byte {
	return []byte{
		// Top-Level Collection 1: Standard Mouse Fallback (Report ID 0x02)
		0x05, 0x01, // Usage Page (Generic Desktop)
		0x09, 0x02, // Usage (Mouse)
		0xA1, 0x01, // Collection (Application)
		0x85, appleReportIDTouch, // Report ID (0x02)
		0x09, 0x01, // Usage (Pointer)
		0xA1, 0x00, // Collection (Physical)
		0x05, 0x09, //   Usage Page (Button)
		0x19, 0x01, //   Usage Minimum (1)
		0x29, 0x03, //   Usage Maximum (3)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x01, //   Logical Maximum (1)
		0x75, 0x01, //   Report Size (1)
		0x95, 0x03, //   Report Count (3)
		0x81, 0x02, //   Input (Data,Var,Abs)
		0x75, 0x05, //   Report Size (5)
		0x95, 0x01, //   Report Count (1)
		0x81, 0x01, //   Input (Const,Array,Abs)
		0x05, 0x01, //   Usage Page (Generic Desktop)
		0x09, 0x30, //   Usage (X)
		0x09, 0x31, //   Usage (Y)
		0x09, 0x38, //   Usage (Wheel)
		0x15, 0x81, //   Logical Minimum (-127)
		0x25, 0x7F, //   Logical Maximum (127)
		0x75, 0x08, //   Report Size (8)
		0x95, 0x03, //   Report Count (3)
		0x81, 0x06, //   Input (Data,Var,Rel)
		0xC0, // End Collection (Physical)
		0xC0, // End Collection (Mouse Application)

		// Top-Level Collection 2: Apple Vendor Multitouch (Usage Page 0xFF00)
		0x06, 0x00, 0xFF, // Usage Page (Vendor Defined 0xFF00)
		0x09, 0x01, // Usage (0x01)
		0xA1, 0x01, // Collection (Application)
		0x15, 0x00, //   Logical Minimum (0)
		0x26, 0xFF, 0x00, // Logical Maximum (255)
		0x75, 0x08, //   Report Size (8)

		// Input Report 0x44 (Apple USB Multitouch)
		0x85, appleReportIDVendor44, // Report ID (0x44)
		0x09, 0x01, // Usage (0x01)
		0x95, 0x3F, // Report Count (63)
		0x81, 0x02, // Input (Data,Var,Abs)

		// Input Report 0x31 (Apple Trackpad 2 Multitouch)
		0x85, appleReportIDVendor31, // Report ID (0x31)
		0x09, 0x01, // Usage (0x01)
		0x95, 0x3F, // Report Count (63)
		0x81, 0x02, // Input (Data,Var,Abs)

		// Feature Report 0x02 (Multitouch Enable: [0x02, 0x01])
		0x85, 0x02, // Report ID (0x02)
		0x09, 0x01, // Usage (0x01)
		0x95, 0x01, // Report Count (1)
		0xB1, 0x02, // Feature (Data,Var,Abs)

		// Feature Report 0xF1 (Apple Multitouch Capability / Activation)
		0x85, 0xF1, // Report ID (0xF1)
		0x09, 0x01, // Usage (0x01)
		0x95, 0x03, // Report Count (3)
		0xB1, 0x02, // Feature (Data,Var,Abs)

		// Feature Report 0xD1 (Sensor Family & Matrix Info)
		0x85, 0xD1, // Report ID (0xD1)
		0x09, 0x01, // Usage (0x01)
		0x95, 0x0F, // Report Count (15)
		0xB1, 0x02, // Feature (Data,Var,Abs)

		// Feature Report 0xD3 (Sensor Physical Dimensions)
		0x85, 0xD3, // Report ID (0xD3)
		0x09, 0x01, // Usage (0x01)
		0x95, 0x0F, // Report Count (15)
		0xB1, 0x02, // Feature (Data,Var,Abs)

		// Feature Report 0xA1 (Sensor Region Parameters)
		0x85, 0xA1, // Report ID (0xA1)
		0x09, 0x01, // Usage (0x01)
		0x95, 0x0F, // Report Count (15)
		0xB1, 0x02, // Feature (Data,Var,Abs)

		// Feature Report 0xD9 (Sensor Surface Geometry)
		0x85, 0xD9, // Report ID (0xD9)
		0x09, 0x01, // Usage (0x01)
		0x95, 0x0F, // Report Count (15)
		0xB1, 0x02, // Feature (Data,Var,Abs)

		// Feature Report 0xDB (Multitouch Info Bundle)
		0x85, 0xDB, // Report ID (0xDB)
		0x09, 0x01, // Usage (0x01)
		0x95, 0x0F, // Report Count (15)
		0xB1, 0x02, // Feature (Data,Var,Abs)
		0xC0, // End Collection (Apple Vendor Application)
	}
}

// scaleAppleX maps normalized 0..4095 X into Apple Magic Trackpad 2 signed 13-bit range [-3678..3934].
func scaleAppleX(x uint16) int16 {
	xc := int32(clampU16(x, hidMaxCoord))
	return int16(appleXMin + xc*(appleXMax-appleXMin)/hidMaxCoord)
}

// scaleAppleY maps normalized 0..4095 Y (0=top, 4095=bottom) into Apple Magic Trackpad 2
// signed 13-bit hardware range [-2478..2587] where +Y is up (matching macOS & Linux hid-magicmouse.c).
func scaleAppleY(y uint16) int16 {
	yc := int32(clampU16(y, hidMaxCoord))
	return int16(appleYMax - yc*(appleYMax-appleYMin)/hidMaxCoord)
}

// encodeAppleTrackpad2Report builds an exact Apple Magic Trackpad 2 USB packet:
// 12-byte header [0x02, buttons, 0, 0, ts0, ts1, ts2, 0, 0, 0, 0, 0] + N*9-byte finger records.
func encodeAppleTrackpad2Report(frame TouchFrame) []byte {
	n := 0
	var buttons byte
	if frame.FrameType != touchFrameRelease {
		buttons = frame.Buttons & 0x07
		if frame.FrameType == touchFrameMultitouch {
			n = int(frame.ContactCount)
			if n > touchMaxContacts {
				n = touchMaxContacts
			}
		}
	}

	buf := make([]byte, appleMTHeaderSize+n*appleMTFingerSize)
	buf[0] = appleReportIDTouch
	buf[1] = buttons
	ts := uint32(frame.ScanTime)
	buf[4] = byte(ts & 0xFF)
	buf[5] = byte((ts >> 8) & 0xFF)
	buf[6] = byte((ts >> 16) & 0xFF)

	for i := 0; i < n; i++ {
		c := frame.Contacts[i]
		tdata := buf[appleMTHeaderSize+i*appleMTFingerSize : appleMTHeaderSize+(i+1)*appleMTFingerSize]

		ax := scaleAppleX(c.X)
		ay := scaleAppleY(c.Y)
		ux := uint32(ax) & 0x1FFF
		uy := uint32(ay) & 0x1FFF

		var state byte = appleFingerLifted
		var touchMajor, touchMinor, size, pressure byte
		if c.TipDown {
			state = appleFingerTouching
			p := c.Pressure
			if p == 0 {
				p = 40
			}
			pressure = p
			touchMajor = 32 + p/4
			touchMinor = 28 + p/4
			size = 16 + p/8
		}

		// Exact bit packing matched to Linux drivers/hid/hid-magicmouse.c & macOS AppleMultitouchDriver:
		//   x = (tdata[1] << 27 | tdata[0] << 19) >> 19
		//   y = -((tdata[3] << 30 | tdata[2] << 22 | tdata[1] << 14) >> 19)
		//   state = tdata[3] & 0xC0 (0x80 = touching [state=4], 0xC0 = lifted [state=7])
		tdata[0] = byte(ux & 0xFF)
		tdata[1] = byte(((ux >> 8) & 0x1F) | ((uy & 0x07) << 5))
		tdata[2] = byte((uy >> 3) & 0xFF)
		tdata[3] = byte((uy>>11)&0x03) | ((state & 0x07) << 5)
		tdata[4] = touchMajor
		tdata[5] = touchMinor
		tdata[6] = size
		tdata[7] = pressure
		tdata[8] = byte((appleNeutralOrient << 5) | (c.ID & 0x0F))
	}

	return buf
}

// encodeAppleFallbackMouseReport builds a 5-byte Report ID 0x02 relative mouse report
// used before the host activates Apple Multitouch via Feature Report 0x02.
func encodeAppleFallbackMouseReport(frame TouchFrame) []byte {
	buf := make([]byte, appleMouseSize)
	buf[0] = appleReportIDTouch
	if frame.FrameType == touchFrameRelease {
		return buf
	}
	buf[1] = frame.Buttons & 0x07
	buf[2] = byte(clampI8(frame.MouseDX, -127, 127))
	buf[3] = byte(clampI8(frame.MouseDY, -127, 127))
	buf[4] = byte(clampI8(frame.MouseWheel, -127, 127))
	return buf
}

// ==================== Apple Magic Trackpad 2 Profile & EP0 Features ====================

type appleProfile struct {
	mu        sync.Mutex
	mtEnabled bool
	fallback  mouseDeltaFallback
}

func newAppleProfile() *appleProfile {
	return &appleProfile{}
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
	a.fallback.Reset()
}

func buildAppleFeatureD1() []byte {
	// Sensor family 0x65 (Magic Trackpad 2) & sensor matrix layout
	return []byte{
		0xD1, 0x65, 0x00, 0x0C, 0x00, 0x1E, 0x00, 0x14,
		0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00,
	}
}

func buildAppleFeatureD3() []byte {
	// Sensor dimensions (160.00 mm x 114.90 mm in 0.01 mm units) + signed X/Y bounds
	out := make([]byte, 16)
	out[0] = 0xD3
	out[1] = 0x01
	binary.LittleEndian.PutUint16(out[2:4], 16000)
	binary.LittleEndian.PutUint16(out[4:6], 11490)
	binary.LittleEndian.PutUint16(out[6:8], uint16(appleXMin&0xFFFF))
	binary.LittleEndian.PutUint16(out[8:10], uint16(appleXMax&0xFFFF))
	binary.LittleEndian.PutUint16(out[10:12], uint16(appleYMin&0xFFFF))
	binary.LittleEndian.PutUint16(out[12:14], uint16(appleYMax&0xFFFF))
	return out
}

func buildAppleFeatureA1() []byte {
	out := make([]byte, 16)
	out[0] = 0xA1
	return out
}

func buildAppleFeatureD9() []byte {
	// Sensor surface descriptor (160.00 mm x 114.90 mm)
	out := make([]byte, 16)
	out[0] = 0xD9
	out[1] = 0x01
	binary.LittleEndian.PutUint32(out[2:6], 16000)
	binary.LittleEndian.PutUint32(out[6:10], 11490)
	return out
}

func buildAppleFeatureDB() []byte {
	out := make([]byte, 16)
	out[0] = 0xDB
	out[1] = 0x01
	out[2] = 0x02
	return out
}

func (a *appleProfile) HandleGetReport(reportType, reportID byte, wLength uint16) ([]byte, bool) {
	a.mu.Lock()
	mtOn := a.mtEnabled
	a.mu.Unlock()

	switch reportType {
	case hidReportTypeFeature:
		switch reportID {
		case 0x02:
			var v byte
			if mtOn {
				v = 0x01
			}
			return []byte{0x02, v}, true
		case 0xF1:
			return []byte{0xF1, 0x01, 0x00, 0x00}, true
		case 0xD1:
			return buildAppleFeatureD1(), true
		case 0xD3:
			return buildAppleFeatureD3(), true
		case 0xA1:
			return buildAppleFeatureA1(), true
		case 0xD9:
			return buildAppleFeatureD9(), true
		case 0xDB:
			return buildAppleFeatureDB(), true
		default:
			// Never stall macOS AppleMultitouchDriver on vendor feature probes.
			sz := int(wLength)
			if sz <= 0 {
				sz = 1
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
		case appleReportIDVendor44, appleReportIDVendor31:
			out := make([]byte, 64)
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
	case 0x02:
		a.mtEnabled = val != 0
		a.fallback.Reset()
		return true
	case 0xF1:
		if val != 0 {
			a.mtEnabled = true
			a.fallback.Reset()
		}
		return true
	default:
		// Accept Apple vendor configuration writes (0xD1/0xD3/0xA1/0xD9/0xDB/etc.) cleanly.
		return true
	}
}

func (a *appleProfile) EncodeFrame(frame TouchFrame) [][]byte {
	a.mu.Lock()
	defer a.mu.Unlock()

	if frame.FrameType == touchFrameRelease {
		return a.releaseLocked(frame.ScanTime)
	}

	if frame.FrameType == touchFrameMouse {
		if a.mtEnabled && frame.MouseDX == 0 && frame.MouseDY == 0 && frame.MouseWheel == 0 {
			// Button click in active Apple Multitouch mode -> 12-byte header carrying clicks at byte[1].
			return [][]byte{encodeAppleTrackpad2Report(frame)}
		}
		return [][]byte{encodeAppleFallbackMouseReport(frame)}
	}

	if a.mtEnabled {
		return [][]byte{encodeAppleTrackpad2Report(frame)}
	}

	dx, dy := a.fallback.Update(frame)
	return [][]byte{encodeAppleFallbackMouseReport(TouchFrame{
		FrameType: touchFrameMouse,
		Buttons:   frame.Buttons & 0x07,
		MouseDX:   dx,
		MouseDY:   dy,
	})}
}

func (a *appleProfile) ReleaseReports(scanTime uint16) [][]byte {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.releaseLocked(scanTime)
}

func (a *appleProfile) releaseLocked(scanTime uint16) [][]byte {
	a.fallback.Reset()
	rel := TouchFrame{FrameType: touchFrameRelease, ScanTime: scanTime}
	if a.mtEnabled {
		return [][]byte{encodeAppleTrackpad2Report(rel)}
	}
	return [][]byte{encodeAppleFallbackMouseReport(rel)}
}
