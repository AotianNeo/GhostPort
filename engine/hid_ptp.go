package main

import (
	"encoding/binary"
	"sync"
)

// ==================== Windows Precision Touchpad (PTP) Constants ====================

const (
	ptpReportIDTouch        = 0x01
	ptpReportIDMouse        = 0x02
	ptpReportIDCapabilities = 0x03
	ptpReportIDCertTHQA     = 0x04
	ptpReportIDInputMode    = 0x05
	ptpReportIDSelective    = 0x06

	ptpInputModeMouse    = 0x00
	ptpInputModeTouchpad = 0x03

	ptpMaxContacts = 5
	ptpButtonType  = 0 // 0 = Depressible / Clickpad

	ptpInputReportSize = 30 // 1B ID + 5*(1B flags/ID + 2B X + 2B Y) + 2B ScanTime + 1B Count + 1B Button
	ptpMouseReportSize = 5  // 1B ID + 1B Buttons + 1B dX + 1B dY + 1B Wheel
)

// ptpTHQABlob is the standard 256-byte public Microsoft WDK Precision Touchpad
// THQA certification blob returned for Feature Report ID 0x04 (Usage Page 0xFF00, Usage 0xC5).
var ptpTHQABlob = [256]byte{
	0xFC, 0x28, 0xFE, 0x84, 0x40, 0xCB, 0x9A, 0x87, 0x0D, 0xBE, 0x57, 0x3C, 0xB6, 0x70, 0x09, 0x88,
	0x07, 0x97, 0x2D, 0x2B, 0xE3, 0x38, 0x34, 0xB6, 0x6C, 0xED, 0xB0, 0xF7, 0xE5, 0x9C, 0xF6, 0xC2,
	0x2E, 0x84, 0x1B, 0xE8, 0xB4, 0x51, 0x78, 0x43, 0x1F, 0x28, 0x4B, 0x7C, 0x2D, 0x53, 0xAF, 0xFC,
	0x47, 0x70, 0x1B, 0x59, 0x6F, 0x74, 0x43, 0xC4, 0xF3, 0x47, 0x18, 0x53, 0x1A, 0xA2, 0xA1, 0x71,
	0xC7, 0x95, 0x0E, 0x31, 0x55, 0x21, 0xD3, 0xB5, 0x1E, 0xE9, 0x0C, 0xBA, 0xEC, 0xB8, 0x89, 0x19,
	0x3E, 0xB3, 0xAF, 0x75, 0x81, 0x9D, 0x53, 0xB9, 0x41, 0x57, 0xF4, 0x6D, 0x39, 0x25, 0x29, 0x7C,
	0x87, 0xD9, 0xB4, 0x98, 0x45, 0x7D, 0xA7, 0x26, 0x9C, 0x65, 0x3B, 0x85, 0x68, 0x89, 0xD7, 0x3B,
	0xBD, 0xFF, 0x14, 0x67, 0xF2, 0x2B, 0xF0, 0x2A, 0x41, 0x54, 0xF0, 0xFD, 0x2C, 0x66, 0x7C, 0xF8,
	0xC0, 0x8F, 0x33, 0x13, 0x03, 0xF1, 0xD3, 0xC1, 0x0B, 0x89, 0xD9, 0x1B, 0x62, 0xCD, 0x51, 0xB7,
	0x80, 0xB8, 0xAF, 0x3A, 0x10, 0xC1, 0x8A, 0x5B, 0xE8, 0x8A, 0x56, 0xF0, 0x8C, 0xAA, 0xFA, 0x35,
	0xE9, 0x42, 0xC4, 0xD8, 0x55, 0xC3, 0x38, 0xCC, 0x2B, 0x53, 0x5C, 0x69, 0x52, 0xD5, 0xC8, 0x73,
	0x02, 0x38, 0x7C, 0x73, 0xB6, 0x41, 0xE7, 0xFF, 0x05, 0xD8, 0x2B, 0x79, 0x9A, 0xE2, 0x34, 0x60,
	0x8F, 0xA3, 0x32, 0x1F, 0x09, 0x78, 0x62, 0xBC, 0x80, 0xE3, 0x0F, 0xBD, 0x65, 0x20, 0x08, 0x13,
	0xC1, 0xE2, 0xEE, 0x53, 0x2D, 0x86, 0x7E, 0xA7, 0x5A, 0xC5, 0xD3, 0x7D, 0x98, 0xBE, 0x31, 0x48,
	0x1F, 0xFB, 0xDA, 0xAF, 0xA2, 0xA8, 0x6A, 0x89, 0xD6, 0xBF, 0xF2, 0xD3, 0x32, 0x2A, 0x9A, 0xE4,
	0xCF, 0x17, 0xB7, 0xB8, 0xF4, 0xE1, 0x33, 0x08, 0x24, 0x8B, 0xC4, 0x43, 0xA5, 0xE5, 0x24, 0xC2,
}

var ptpReportDescriptor = buildPtpReportDescriptor()

func buildPtpReportDescriptor() []byte {
	var d []byte

	// Top-Level Collection 1: Windows Precision Touchpad (5-Finger Parallel Mode)
	d = append(d,
		0x05, 0x0D, // Usage Page (Digitizers)
		0x09, 0x05, // Usage (Touch Pad)
		0xA1, 0x01, // Collection (Application)
		0x85, ptpReportIDTouch, // Report ID (1)
	)

	// 5 parallel Finger Logical Collections (each exactly 5 bytes = 40 bits)
	fingerBlock := []byte{
		0x05, 0x0D, // Usage Page (Digitizers)
		0x09, 0x22, // Usage (Finger)
		0xA1, 0x02, // Collection (Logical)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x01, //   Logical Maximum (1)
		0x09, 0x47, //   Usage (Confidence)     [bit 0]
		0x09, 0x42, //   Usage (Tip Switch)     [bit 1]
		0x75, 0x01, //   Report Size (1)
		0x95, 0x02, //   Report Count (2)
		0x81, 0x02, //   Input (Data,Var,Abs)
		0x75, 0x02, //   Report Size (2)
		0x95, 0x01, //   Report Count (1)
		0x81, 0x03, //   Input (Const,Var,Abs)  [bits 2..3 pad]
		0x25, 0x0F, //   Logical Maximum (15)
		0x09, 0x51, //   Usage (Contact Identifier)
		0x75, 0x04, //   Report Size (4)
		0x95, 0x01, //   Report Count (1)
		0x81, 0x02, //   Input (Data,Var,Abs)   [bits 4..7]
		0x05, 0x01, //   Usage Page (Generic Desktop)
		0x55, 0x0E, //   Unit Exponent (-2)     [10^-2 cm = 0.1 mm]
		0x65, 0x11, //   Unit (SI Linear: cm)
		0x35, 0x00, //   Physical Minimum (0)
		0x46, 0xE8, 0x03, // Physical Maximum (1000) [100.0 mm]
		0x15, 0x00, //   Logical Minimum (0)
		0x26, 0xFF, 0x0F, // Logical Maximum (4095)
		0x75, 0x10, //   Report Size (16)
		0x95, 0x01, //   Report Count (1)
		0x09, 0x30, //   Usage (X)
		0x81, 0x02, //   Input (Data,Var,Abs)
		0x46, 0x80, 0x02, // Physical Maximum (640)  [64.0 mm]
		0x09, 0x31, //   Usage (Y)
		0x81, 0x02, //   Input (Data,Var,Abs)
		0x55, 0x00, //   Unit Exponent (0)
		0x65, 0x00, //   Unit (None)
		0x35, 0x00, //   Physical Minimum (0)
		0x45, 0x00, //   Physical Maximum (0)
		0xC0, // End Collection (Logical)
	}
	for i := 0; i < ptpMaxContacts; i++ {
		d = append(d, fingerBlock...)
	}

	// Scan Time (uint16, 100us ticks), Contact Count (uint8), Clickpad Button 1, Feature 0x03 & 0x04
	d = append(d,
		0x05, 0x0D, // Usage Page (Digitizers)
		0x55, 0x0C, // Unit Exponent (-4) -> 10^-4 s = 100 us
		0x66, 0x01, 0x10, // Unit (SI Time: Seconds)
		0x35, 0x00, // Physical Minimum (0)
		0x47, 0xFF, 0xFF, 0x00, 0x00, // Physical Maximum (65535)
		0x15, 0x00, // Logical Minimum (0)
		0x27, 0xFF, 0xFF, 0x00, 0x00, // Logical Maximum (65535)
		0x75, 0x10, // Report Size (16)
		0x95, 0x01, // Report Count (1)
		0x09, 0x56, // Usage (Scan Time)
		0x81, 0x02, // Input (Data,Var,Abs)

		0x55, 0x00, // Unit Exponent (0)
		0x65, 0x00, // Unit (None)
		0x35, 0x00, // Physical Minimum (0)
		0x45, 0x00, // Physical Maximum (0)

		0x09, 0x54, // Usage (Contact Count)
		0x15, 0x00, // Logical Minimum (0)
		0x25, ptpMaxContacts, // Logical Maximum (5)
		0x75, 0x08, // Report Size (8)
		0x95, 0x01, // Report Count (1)
		0x81, 0x02, // Input (Data,Var,Abs)

		0x05, 0x09, // Usage Page (Button)
		0x09, 0x01, // Usage (Button 1 - Clickpad)
		0x15, 0x00, // Logical Minimum (0)
		0x25, 0x01, // Logical Maximum (1)
		0x75, 0x01, // Report Size (1)
		0x95, 0x01, // Report Count (1)
		0x81, 0x02, // Input (Data,Var,Abs)
		0x75, 0x07, // Report Size (7)
		0x95, 0x01, // Report Count (1)
		0x81, 0x03, // Input (Const,Var,Abs)

		// Feature Report ID 3: Device Capabilities (ContactCountMax=5, ButtonType=0 Clickpad)
		0x85, ptpReportIDCapabilities, // Report ID (3)
		0x05, 0x0D, // Usage Page (Digitizers)
		0x09, 0x55, // Usage (Contact Count Maximum)
		0x09, 0x59, // Usage (Pad Type / Button Type)
		0x15, 0x00, // Logical Minimum (0)
		0x25, 0x0F, // Logical Maximum (15)
		0x75, 0x04, // Report Size (4)
		0x95, 0x02, // Report Count (2)
		0xB1, 0x02, // Feature (Data,Var,Abs)

		// Feature Report ID 4: 256-byte Windows Precision Touchpad THQA Certification Blob
		0x85, ptpReportIDCertTHQA, // Report ID (4)
		0x06, 0x00, 0xFF, // Usage Page (Vendor Defined 0xFF00)
		0x09, 0xC5, // Usage (0xC5 - PTPHQA)
		0x15, 0x00, // Logical Minimum (0)
		0x26, 0xFF, 0x00, // Logical Maximum (255)
		0x75, 0x08, // Report Size (8)
		0x96, 0x00, 0x01, // Report Count (256)
		0xB1, 0x02, // Feature (Data,Var,Abs)
		0xC0, // End Collection (Touch Pad Application)
	)

	// Top-Level Collection 2: Digitizer Configuration (Input Mode 0x05 & Selective Reporting 0x06)
	d = append(d,
		0x05, 0x0D, // Usage Page (Digitizers)
		0x09, 0x0E, // Usage (Configuration)
		0xA1, 0x01, // Collection (Application)

		// Feature Report ID 5: Input Mode (0x00 = Mouse, 0x03 = Precision Touchpad)
		0x85, ptpReportIDInputMode, // Report ID (5)
		0x09, 0x23, // Usage (Device Settings)
		0xA1, 0x02, // Collection (Logical)
		0x09, 0x52, //   Usage (Device Mode)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x0A, //   Logical Maximum (10)
		0x75, 0x08, //   Report Size (8)
		0x95, 0x01, //   Report Count (1)
		0xB1, 0x02, //   Feature (Data,Var,Abs)
		0xC0, // End Collection (Logical)

		// Feature Report ID 6: Selective Reporting (Surface Switch, Button Switch)
		0x85, ptpReportIDSelective, // Report ID (6)
		0x09, 0x23, // Usage (Device Settings)
		0xA1, 0x02, // Collection (Logical)
		0x09, 0x57, //   Usage (Surface Switch)
		0x09, 0x58, //   Usage (Button Switch)
		0x15, 0x00, //   Logical Minimum (0)
		0x25, 0x01, //   Logical Maximum (1)
		0x75, 0x01, //   Report Size (1)
		0x95, 0x02, //   Report Count (2)
		0xB1, 0x02, //   Feature (Data,Var,Abs)
		0x75, 0x06, //   Report Size (6)
		0x95, 0x01, //   Report Count (1)
		0xB1, 0x03, //   Feature (Const,Var,Abs)
		0xC0, // End Collection (Logical)
		0xC0, // End Collection (Configuration Application)
	)

	// Top-Level Collection 3: Fallback Standard Mouse (Report ID 0x02) for BIOS / non-PTP hosts
	d = append(d,
		0x05, 0x01, // Usage Page (Generic Desktop)
		0x09, 0x02, // Usage (Mouse)
		0xA1, 0x01, // Collection (Application)
		0x85, ptpReportIDMouse, // Report ID (2)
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
	)

	return d
}

// encodePtpInputReport builds a 30-byte Report ID 0x01 Windows Precision Touchpad input report.
func encodePtpInputReport(frame TouchFrame) []byte {
	buf := make([]byte, ptpInputReportSize)
	buf[0] = ptpReportIDTouch
	if frame.FrameType == touchFrameRelease {
		binary.LittleEndian.PutUint16(buf[26:28], frame.ScanTime)
		return buf
	}

	cnt := frame.ContactCount
	if cnt > ptpMaxContacts {
		cnt = ptpMaxContacts
	}
	for i := 0; i < ptpMaxContacts; i++ {
		c := frame.Contacts[i]
		var flags byte
		if c.Confidence {
			flags |= 0x01
		}
		if c.TipDown {
			flags |= 0x02
		}
		flags |= (c.ID & 0x0F) << 4

		off := 1 + i*5
		buf[off] = flags
		binary.LittleEndian.PutUint16(buf[off+1:off+3], clampU16(c.X, hidMaxCoord))
		binary.LittleEndian.PutUint16(buf[off+3:off+5], clampU16(c.Y, hidMaxCoord))
	}
	binary.LittleEndian.PutUint16(buf[26:28], frame.ScanTime)
	buf[28] = cnt
	buf[29] = frame.Buttons & 0x01
	return buf
}

// encodeFallbackMouseReport builds a 5-byte Report ID 0x02 standard Mouse input report.
func encodeFallbackMouseReport(frame TouchFrame) []byte {
	buf := make([]byte, ptpMouseReportSize)
	buf[0] = ptpReportIDMouse
	if frame.FrameType == touchFrameRelease {
		return buf
	}
	buf[1] = frame.Buttons & 0x07
	buf[2] = byte(clampI8(frame.MouseDX, -127, 127))
	buf[3] = byte(clampI8(frame.MouseDY, -127, 127))
	buf[4] = byte(clampI8(frame.MouseWheel, -127, 127))
	return buf
}

// ==================== PTP HID Profile State Machine ====================

type ptpProfile struct {
	mu               sync.Mutex
	inputMode        byte
	surfaceSwitch    bool
	buttonSwitch     bool
	mouseButtonsHeld uint8
	fallback         mouseDeltaFallback
}

func newPtpProfile() *ptpProfile {
	return &ptpProfile{
		inputMode:     ptpInputModeMouse,
		surfaceSwitch: true,
		buttonSwitch:  true,
	}
}

func (p *ptpProfile) ModeName() string { return "ptp" }
func (p *ptpProfile) InterfaceString() string {
	return "GhostPort Precision Touchpad"
}
func (p *ptpProfile) ReportDescriptor() []byte { return ptpReportDescriptor }

func (p *ptpProfile) Reset() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.inputMode = ptpInputModeMouse
	p.surfaceSwitch = true
	p.buttonSwitch = true
	p.mouseButtonsHeld = 0
	p.fallback.Reset()
}

func (p *ptpProfile) HandleGetReport(reportType, reportID byte, wLength uint16) ([]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()

	switch reportType {
	case hidReportTypeFeature:
		switch reportID {
		case ptpReportIDCapabilities:
			val := byte((ptpButtonType&0x0F)<<4 | (ptpMaxContacts & 0x0F))
			return []byte{ptpReportIDCapabilities, val}, true
		case ptpReportIDCertTHQA:
			out := make([]byte, 1+len(ptpTHQABlob))
			out[0] = ptpReportIDCertTHQA
			copy(out[1:], ptpTHQABlob[:])
			return out, true
		case ptpReportIDInputMode:
			return []byte{ptpReportIDInputMode, p.inputMode}, true
		case ptpReportIDSelective:
			var bits byte
			if p.surfaceSwitch {
				bits |= 0x01
			}
			if p.buttonSwitch {
				bits |= 0x02
			}
			return []byte{ptpReportIDSelective, bits}, true
		}
	case hidReportTypeInput:
		switch reportID {
		case ptpReportIDTouch:
			return encodePtpInputReport(TouchFrame{FrameType: touchFrameRelease}), true
		case ptpReportIDMouse:
			return encodeFallbackMouseReport(TouchFrame{FrameType: touchFrameRelease}), true
		}
	}
	return nil, false
}

func (p *ptpProfile) HandleSetReport(reportType, reportID byte, data []byte) bool {
	if reportType != hidReportTypeFeature {
		return false
	}
	var val byte
	if len(data) >= 2 {
		val = data[1]
	} else if len(data) == 1 {
		val = data[0]
	} else {
		return false
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	switch reportID {
	case ptpReportIDInputMode:
		p.inputMode = val
		p.fallback.Reset()
		return true
	case ptpReportIDSelective:
		p.surfaceSwitch = (val & 0x01) != 0
		p.buttonSwitch = (val & 0x02) != 0
		return true
	default:
		return false
	}
}

func (p *ptpProfile) EncodeFrame(frame TouchFrame) [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()

	if frame.FrameType == touchFrameRelease {
		return p.releaseLocked(frame.ScanTime)
	}

	if frame.FrameType == touchFrameMouse {
		p.mouseButtonsHeld = frame.Buttons & 0x07
		return [][]byte{encodeFallbackMouseReport(frame)}
	}

	// Multitouch frame: emit native 5-finger PTP when host selected Input Mode 0x03,
	// or smooth relative mouse fallback on BIOS / non-PTP hosts.
	if p.inputMode == ptpInputModeTouchpad {
		f := frame
		if !p.surfaceSwitch {
			f.ContactCount = 0
			f.Contacts = [touchMaxContacts]TouchContact{}
		}
		if !p.buttonSwitch {
			f.Buttons &^= 0x01
		}
		out := [][]byte{encodePtpInputReport(f)}

		// Forward dedicated right/middle UI buttons over the Mouse TLC so they work in PTP mode too.
		rmBtns := frame.Buttons & 0x06
		if rmBtns != (p.mouseButtonsHeld & 0x06) {
			p.mouseButtonsHeld = rmBtns
			out = append(out, encodeFallbackMouseReport(TouchFrame{
				FrameType: touchFrameMouse,
				Buttons:   rmBtns,
			}))
		}
		return out
	}

	dx, dy := p.fallback.Update(frame)
	p.mouseButtonsHeld = frame.Buttons & 0x07
	return [][]byte{encodeFallbackMouseReport(TouchFrame{
		FrameType: touchFrameMouse,
		Buttons:   frame.Buttons & 0x07,
		MouseDX:   dx,
		MouseDY:   dy,
	})}
}

func (p *ptpProfile) ReleaseReports(scanTime uint16) [][]byte {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.releaseLocked(scanTime)
}

func (p *ptpProfile) releaseLocked(scanTime uint16) [][]byte {
	p.fallback.Reset()
	hadMouseBtns := p.mouseButtonsHeld != 0
	p.mouseButtonsHeld = 0

	rel := TouchFrame{FrameType: touchFrameRelease, ScanTime: scanTime}
	if p.inputMode == ptpInputModeTouchpad {
		out := [][]byte{encodePtpInputReport(rel)}
		if hadMouseBtns {
			out = append(out, encodeFallbackMouseReport(rel))
		}
		return out
	}
	return [][]byte{encodeFallbackMouseReport(rel)}
}
