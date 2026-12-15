package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

type parsedHidReportDesc struct {
	collectionCount int
	reportIDs       map[byte]bool
	inputBits       map[byte]int
	outputBits      map[byte]int
	featureBits     map[byte]int
}

// parseHidReportDescriptor walks a USB HID 1.11 Report Descriptor byte-by-byte,
// validating item framing, balanced Collection/End Collection nesting, and exact bit counts.
func parseHidReportDescriptor(t *testing.T, desc []byte) parsedHidReportDesc {
	t.Helper()
	res := parsedHidReportDesc{
		reportIDs:   make(map[byte]bool),
		inputBits:   make(map[byte]int),
		outputBits:  make(map[byte]int),
		featureBits: make(map[byte]int),
	}

	depth := 0
	var reportSize, reportCount int
	var reportID byte

	for i := 0; i < len(desc); {
		prefix := desc[i]
		i++
		if prefix == 0xFE {
			t.Fatalf("unexpected long item at offset %d", i-1)
		}
		sizeCode := prefix & 0x03
		dataLen := int(sizeCode)
		if sizeCode == 3 {
			dataLen = 4
		}
		if i+dataLen > len(desc) {
			t.Fatalf("truncated HID item at offset %d: need %d bytes, have %d", i-1, dataLen, len(desc)-i)
		}
		var uval uint32
		for b := 0; b < dataLen; b++ {
			uval |= uint32(desc[i+b]) << (8 * b)
		}
		i += dataLen

		bType := (prefix >> 2) & 0x03 // 0=Main, 1=Global, 2=Local
		bTag := (prefix >> 4) & 0x0F

		switch bType {
		case 0: // Main items
			switch bTag {
			case 0x08: // Input
				res.inputBits[reportID] += reportSize * reportCount
			case 0x09: // Output
				res.outputBits[reportID] += reportSize * reportCount
			case 0x0B: // Feature
				res.featureBits[reportID] += reportSize * reportCount
			case 0x0A: // Collection
				depth++
				res.collectionCount++
			case 0x0C: // End Collection
				depth--
				if depth < 0 {
					t.Fatalf("unbalanced End Collection at offset %d", i)
				}
			}
		case 1: // Global items
			switch bTag {
			case 0x07: // Report Size
				reportSize = int(uval)
			case 0x08: // Report ID
				reportID = byte(uval)
				res.reportIDs[reportID] = true
			case 0x09: // Report Count
				reportCount = int(uval)
			}
		}
	}

	if depth != 0 {
		t.Fatalf("unclosed HID collections at end of descriptor: depth=%d", depth)
	}
	return res
}

func TestPtpReportDescriptorAndTHQABlob(t *testing.T) {
	p := newPtpProfile()
	rd := p.ReportDescriptor()
	parsed := parseHidReportDescriptor(t, rd)

	if parsed.collectionCount < 8 {
		t.Fatalf("expected >=8 collections (TouchPad + 5 Fingers + Config + 2 Settings + Mouse + Pointer), got %d", parsed.collectionCount)
	}

	// Verify exact Report IDs 1..6 exist
	for id := byte(1); id <= 6; id++ {
		if !parsed.reportIDs[id] {
			t.Fatalf("missing Report ID 0x%02x in PTP descriptor", id)
		}
	}

	// Verify exact bit sizes (all byte-aligned and matching encoders & Feature handlers)
	if got := parsed.inputBits[ptpReportIDTouch]; got != (ptpInputReportSize-1)*8 {
		t.Fatalf("PTP Input Report 0x01 bits = %d, want %d", got, (ptpInputReportSize-1)*8)
	}
	if got := parsed.inputBits[ptpReportIDMouse]; got != (ptpMouseReportSize-1)*8 {
		t.Fatalf("Mouse Input Report 0x02 bits = %d, want %d", got, (ptpMouseReportSize-1)*8)
	}
	if got := parsed.featureBits[ptpReportIDCapabilities]; got != 8 {
		t.Fatalf("Feature 0x03 Capabilities bits = %d, want 8", got)
	}
	if got := parsed.featureBits[ptpReportIDCertTHQA]; got != 256*8 {
		t.Fatalf("Feature 0x04 THQA bits = %d, want %d", got, 256*8)
	}
	if got := parsed.featureBits[ptpReportIDInputMode]; got != 8 {
		t.Fatalf("Feature 0x05 InputMode bits = %d, want 8", got)
	}
	if got := parsed.featureBits[ptpReportIDSelective]; got != 8 {
		t.Fatalf("Feature 0x06 Selective bits = %d, want 8", got)
	}

	// Verify 256-byte Microsoft WDK THQA Certification Blob
	if len(ptpTHQABlob) != 256 {
		t.Fatalf("ptpTHQABlob length = %d, want 256", len(ptpTHQABlob))
	}
	wantHead := []byte{0xFC, 0x28, 0xFE, 0x84, 0x40, 0xCB, 0x9A, 0x87, 0x0D, 0xBE, 0x57, 0x3C, 0xB6, 0x70, 0x09, 0x88}
	if !bytes.Equal(ptpTHQABlob[:16], wantHead) {
		t.Fatalf("unexpected THQA head: %x", ptpTHQABlob[:16])
	}
	cert, ok := p.HandleGetReport(hidReportTypeFeature, ptpReportIDCertTHQA, 257)
	if !ok || len(cert) != 257 || cert[0] != ptpReportIDCertTHQA || !bytes.Equal(cert[1:], ptpTHQABlob[:]) {
		t.Fatalf("GET_REPORT(Feature, 0x04) mismatch: ok=%v len=%d", ok, len(cert))
	}

	caps, ok := p.HandleGetReport(hidReportTypeFeature, ptpReportIDCapabilities, 2)
	if !ok || !bytes.Equal(caps, []byte{0x03, 0x05}) {
		t.Fatalf("GET_REPORT(Feature, 0x03) = %x (ok=%v), want [03 05]", caps, ok)
	}
}

func TestPtp5FingerEncodingAndModeSwitch(t *testing.T) {
	frame := TouchFrame{
		FrameType:    touchFrameMultitouch,
		Buttons:      0x01,
		ContactCount: 5,
		ScanTime:     0x1234,
		Contacts: [touchMaxContacts]TouchContact{
			{ID: 0, TipDown: true, Confidence: true, Pressure: 100, X: 0, Y: 0},
			{ID: 1, TipDown: true, Confidence: true, Pressure: 120, X: 2048, Y: 1024},
			{ID: 2, TipDown: true, Confidence: false, Pressure: 80, X: 4095, Y: 4095},
			{ID: 3, TipDown: false, Confidence: true, Pressure: 0, X: 5000, Y: 6000}, // clamped to 4095
			{ID: 15, TipDown: true, Confidence: true, Pressure: 255, X: 123, Y: 456},
		},
	}

	pkt := encodePtpInputReport(frame)
	if len(pkt) != ptpInputReportSize {
		t.Fatalf("PTP report len = %d, want %d", len(pkt), ptpInputReportSize)
	}
	if pkt[0] != ptpReportIDTouch {
		t.Fatalf("report ID = 0x%02x, want 0x01", pkt[0])
	}
	// Slot 0: ID=0, TipDown=1 (0x02), Confidence=1 (0x01) -> 0x03, X=0, Y=0
	if pkt[1] != 0x03 || binary.LittleEndian.Uint16(pkt[2:4]) != 0 || binary.LittleEndian.Uint16(pkt[4:6]) != 0 {
		t.Fatalf("slot 0 mismatch: %x", pkt[1:6])
	}
	// Slot 1: ID=1 (0x10) | 0x03 = 0x13, X=2048, Y=1024
	if pkt[6] != 0x13 || binary.LittleEndian.Uint16(pkt[7:9]) != 2048 || binary.LittleEndian.Uint16(pkt[9:11]) != 1024 {
		t.Fatalf("slot 1 mismatch: %x", pkt[6:11])
	}
	// Slot 2: ID=2 (0x20) | TipDown(0x02) = 0x22, X=4095, Y=4095
	if pkt[11] != 0x22 || binary.LittleEndian.Uint16(pkt[12:14]) != 4095 || binary.LittleEndian.Uint16(pkt[14:16]) != 4095 {
		t.Fatalf("slot 2 mismatch: %x", pkt[11:16])
	}
	// Slot 3: ID=3 (0x30) | Confidence(0x01) = 0x31, X=4095 (clamped), Y=4095 (clamped)
	if pkt[16] != 0x31 || binary.LittleEndian.Uint16(pkt[17:19]) != 4095 || binary.LittleEndian.Uint16(pkt[19:21]) != 4095 {
		t.Fatalf("slot 3 mismatch: %x", pkt[16:21])
	}
	// Slot 4: ID=15 (0xF0) | 0x03 = 0xF3, X=123, Y=456
	if pkt[21] != 0xF3 || binary.LittleEndian.Uint16(pkt[22:24]) != 123 || binary.LittleEndian.Uint16(pkt[24:26]) != 456 {
		t.Fatalf("slot 4 mismatch: %x", pkt[21:26])
	}
	// ScanTime, ContactCount, Clickpad Button
	if got := binary.LittleEndian.Uint16(pkt[26:28]); got != 0x1234 {
		t.Fatalf("ScanTime = 0x%04x, want 0x1234", got)
	}
	if pkt[28] != 5 || pkt[29] != 1 {
		t.Fatalf("ContactCount=%d Button=%d, want 5, 1", pkt[28], pkt[29])
	}

	// Fallback Mouse Report encoding & -128 clamping
	mPkt := encodeFallbackMouseReport(TouchFrame{
		FrameType:  touchFrameMouse,
		Buttons:    0x05,
		MouseDX:    -128,
		MouseDY:    42,
		MouseWheel: -3,
	})
	if !bytes.Equal(mPkt, []byte{0x02, 0x05, 0x81, 42, 0xFD}) {
		t.Fatalf("fallback mouse report mismatch: %x", mPkt)
	}

	// Profile starts in Mouse mode (0x00) -> translates touch deltas into Report ID 0x02
	p := newPtpProfile()
	out0 := p.EncodeFrame(TouchFrame{
		FrameType:    touchFrameMultitouch,
		ContactCount: 1,
		Contacts:     [touchMaxContacts]TouchContact{{ID: 1, TipDown: true, X: 100, Y: 200}},
	})
	out1 := p.EncodeFrame(TouchFrame{
		FrameType:    touchFrameMultitouch,
		ContactCount: 1,
		Contacts:     [touchMaxContacts]TouchContact{{ID: 1, TipDown: true, X: 140, Y: 180}},
	})
	if len(out0) != 1 || out0[0][0] != ptpReportIDMouse || len(out1) != 1 || out1[0][0] != ptpReportIDMouse {
		t.Fatalf("expected Mouse fallback reports before InputMode=0x03")
	}
	if int8(out1[0][2]) != 10 || int8(out1[0][3]) != -5 {
		t.Fatalf("mouse fallback delta = (%d, %d), want (10, -5)", int8(out1[0][2]), int8(out1[0][3]))
	}

	// Host enables PTP via SET_REPORT(Feature, 0x05, [0x05, 0x03])
	if !p.HandleSetReport(hidReportTypeFeature, ptpReportIDInputMode, []byte{0x05, 0x03}) {
		t.Fatalf("SET_REPORT InputMode failed")
	}
	modeResp, ok := p.HandleGetReport(hidReportTypeFeature, ptpReportIDInputMode, 2)
	if !ok || !bytes.Equal(modeResp, []byte{0x05, 0x03}) {
		t.Fatalf("GET_REPORT InputMode = %x, want [05 03]", modeResp)
	}
	ptpOut := p.EncodeFrame(frame)
	if len(ptpOut) != 1 || len(ptpOut[0]) != ptpInputReportSize || ptpOut[0][0] != ptpReportIDTouch {
		t.Fatalf("expected 30B PTP report after InputMode=0x03, got %d pkts", len(ptpOut))
	}

	// Selective Reporting disable surface (0x02 = button only)
	if !p.HandleSetReport(hidReportTypeFeature, ptpReportIDSelective, []byte{0x06, 0x02}) {
		t.Fatalf("SET_REPORT Selective failed")
	}
	selOut := p.EncodeFrame(frame)
	if selOut[0][28] != 0 || selOut[0][29] != 1 {
		t.Fatalf("selective surface=0 button=1 failed: count=%d btn=%d", selOut[0][28], selOut[0][29])
	}
}

func TestAppleMagicTrackpad2DescriptorEncodingAndFeatures(t *testing.T) {
	a := newAppleProfile()
	parsed := parseHidReportDescriptor(t, a.ReportDescriptor())

	// Verify report IDs and byte-aligned sizes
	if parsed.inputBits[appleReportIDTouch] != (appleMouseSize-1)*8 {
		t.Fatalf("Apple Mouse 0x02 bits = %d, want %d", parsed.inputBits[appleReportIDTouch], (appleMouseSize-1)*8)
	}
	if parsed.inputBits[appleReportIDVendor3F] != 16*8 {
		t.Fatalf("Apple TouchPad 0x3F bits = %d, want %d", parsed.inputBits[appleReportIDVendor3F], 16*8)
	}
	if parsed.inputBits[appleReportIDVendor44] != 63*8 {
		t.Fatalf("Apple Vendor 0x44 bits = %d, want %d", parsed.inputBits[appleReportIDVendor44], 63*8)
	}
	if parsed.featureBits[0xDB] != 73*8 {
		t.Fatalf("Apple Feature 0xDB bits = %d, want %d", parsed.featureBits[0xDB], 73*8)
	}

	// Verify two-step 0x01 register length selector + direct GET_REPORT for all Apple sensor registers
	expectedLens := map[byte]int{
		0xDB: 0x49,
		0xD1: 0x01,
		0xD3: 0x0C,
		0xD0: 0x0F,
		0xA1: 0x06,
		0xD9: 0x10,
		0x7F: 0x04,
		0xC8: 0x01,
	}
	for reg, wantPayloadLen := range expectedLens {
		if !a.HandleSetReport(hidReportTypeFeature, 0x01, []byte{0x01, reg}) {
			t.Fatalf("SET_REPORT(0x01, [0x01, 0x%02x]) failed", reg)
		}
		selResp, ok := a.HandleGetReport(hidReportTypeFeature, 0x01, 16)
		if !ok || len(selResp) != 5 || selResp[0] != 0x01 || selResp[1] != reg || int(binary.LittleEndian.Uint16(selResp[3:5])) != wantPayloadLen {
			t.Fatalf("GET_REPORT(0x01) for reg 0x%02x mismatch: ok=%v resp=%x", reg, ok, selResp)
		}
		regResp, ok := a.HandleGetReport(hidReportTypeFeature, reg, 128)
		if !ok || len(regResp) != wantPayloadLen+1 || regResp[0] != reg {
			t.Fatalf("GET_REPORT(0x%02x) mismatch: ok=%v len=%d want=%d resp=%x", reg, ok, len(regResp), wantPayloadLen+1, regResp)
		}
	}

	// Verify exact packet lengths 12 + 9*N for N = 0..5 and header fields (TouchActive, 0x31, timestamp)
	for n := 0; n <= touchMaxContacts; n++ {
		f := TouchFrame{
			FrameType:    touchFrameMultitouch,
			Buttons:      0x01,
			ContactCount: uint8(n),
			ScanTime:     0x5678,
		}
		pkt := encodeAppleTrackpad2Report(f)
		wantLen := 12 + 9*n
		if len(pkt) != wantLen {
			t.Fatalf("N=%d packet len = %d, want %d", n, len(pkt), wantLen)
		}
		if pkt[0] != 0x02 || pkt[1] != 0x01 || pkt[7] != 0x03 || pkt[8] != 0x31 || (pkt[9]&0x07) != 0x04 {
			t.Fatalf("N=%d header mismatch: %x", n, pkt[:12])
		}
	}

	// Verify exact macOS AppleMultitouchDevice / VoodooInput bit-unpacking round-trip
	testFrame := TouchFrame{
		FrameType:    touchFrameMultitouch,
		Buttons:      0x00,
		ContactCount: 3,
		ScanTime:     0x001234,
		Contacts: [touchMaxContacts]TouchContact{
			{ID: 0, TipDown: true, Confidence: true, Pressure: 80, X: 0, Y: 0},          // top-left: X=-4067, Y=+2603
			{ID: 1, TipDown: true, Confidence: true, Pressure: 120, X: 4095, Y: 4095},   // bottom-right: X=+4067, Y=-2603
			{ID: 8, TipDown: false, Confidence: true, Pressure: 0, X: 2048, Y: 2048},    // lifted center
		},
	}

	pkt := encodeAppleTrackpad2Report(testFrame)
	if len(pkt) != 12+3*9 {
		t.Fatalf("len = %d, want 39", len(pkt))
	}

	type decodedAppleFinger struct {
		id          byte
		x           int16
		y           int16
		fingerType  byte
		stateVal    byte
		orientation int8
		touchMajor  byte
		touchMinor  byte
		size        byte
		pressure    byte
	}
	decodeFinger := func(tdata []byte) decodedAppleFinger {
		x := int16((int32(tdata[1])<<27 | int32(tdata[0])<<19) >> 19)
		y := int16((int32(tdata[3])<<30 | int32(tdata[2])<<22 | int32(tdata[1])<<14) >> 19)
		return decodedAppleFinger{
			id:          tdata[8] & 0x0F,
			x:           x,
			y:           y,
			fingerType:  (tdata[3] >> 2) & 0x07,
			stateVal:    tdata[3] >> 5,
			orientation: int8(tdata[8]>>5) - 4,
			touchMajor:  tdata[4],
			touchMinor:  tdata[5],
			size:        tdata[6],
			pressure:    tdata[7],
		}
	}

	f0 := decodeFinger(pkt[12:21])
	if f0.id != 1 || f0.x != -(appleMT2MaxX/2) || f0.y != (appleMT2MaxY/2) || f0.fingerType != appleFingerTypeIndex || f0.stateVal != appleTouchStateActive || f0.orientation != 0 {
		t.Fatalf("finger 0 decoded mismatch: %+v", f0)
	}
	f1 := decodeFinger(pkt[21:30])
	if f1.id != 2 || f1.x != (appleMT2MaxX/2) || f1.y != -(appleMT2MaxY/2) || f1.fingerType != appleFingerTypeIndex || f1.stateVal != appleTouchStateActive || f1.orientation != 0 {
		t.Fatalf("finger 1 decoded mismatch: %+v", f1)
	}
	f2 := decodeFinger(pkt[30:39])
	if f2.id != 9 || f2.stateVal != appleTouchStateStop || f2.orientation != 0 || f2.pressure != 0 || f2.touchMajor != 0 {
		t.Fatalf("finger 2 (lifted) decoded mismatch: %+v", f2)
	}

	// Before MT activation: 8B fallback mouse report; after SET_REPORT(0x02, [0x02, 0x01]): Start -> Active -> 3-pkt lift
	preOut := a.EncodeFrame(testFrame)
	if len(preOut) != 1 || len(preOut[0]) != appleMouseSize {
		t.Fatalf("expected 8B fallback mouse before MT activation, got %d pkts len=%d", len(preOut), len(preOut[0]))
	}
	if !a.HandleSetReport(hidReportTypeFeature, 0x02, []byte{0x02, 0x01}) {
		t.Fatalf("Apple MT activation failed")
	}
	startOut := a.EncodeFrame(testFrame)
	if len(startOut) != 1 || len(startOut[0]) != 39 || decodeFinger(startOut[0][12:21]).stateVal != appleTouchStateStart {
		t.Fatalf("expected kTouchStateStart(3) on first touch, got %+v", decodeFinger(startOut[0][12:21]))
	}
	activeOut := a.EncodeFrame(testFrame)
	if len(activeOut) != 1 || decodeFinger(activeOut[0][12:21]).stateVal != appleTouchStateActive {
		t.Fatalf("expected kTouchStateActive(4) on second touch, got %+v", decodeFinger(activeOut[0][12:21]))
	}
	liftFrame := TouchFrame{
		FrameType:    touchFrameMultitouch,
		ContactCount: 1,
		Contacts:     [touchMaxContacts]TouchContact{{ID: 0, TipDown: false, X: 1000, Y: 1000}},
	}
	liftOut := a.EncodeFrame(liftFrame)
	if len(liftOut) != 3 || liftOut[0][7] != 0x02 || len(liftOut[2]) != appleMTHeaderSize {
		t.Fatalf("expected 3-packet lift sequence, got %d pkts", len(liftOut))
	}
}

func TestFunctionFSHidDescriptors(t *testing.T) {
	rdLen := uint16(len(ptpReportDescriptor))
	descs := buildHidDescriptors(rdLen)

	magic := binary.LittleEndian.Uint32(descs[0:4])
	totalLen := binary.LittleEndian.Uint32(descs[4:8])
	flags := binary.LittleEndian.Uint32(descs[8:12])
	fsCount := binary.LittleEndian.Uint32(descs[12:16])
	hsCount := binary.LittleEndian.Uint32(descs[16:20])
	ssCount := binary.LittleEndian.Uint32(descs[20:24])

	if magic != ffsDescriptorsMagicV2 || int(totalLen) != len(descs) {
		t.Fatalf("bad FFS v2 header: magic=%d totalLen=%d actual=%d", magic, totalLen, len(descs))
	}
	if flags != (ffsHasFSDesc | ffsHasHSDesc | ffsHasSSDesc) {
		t.Fatalf("bad FFS flags: %d", flags)
	}
	if fsCount != 3 || hsCount != 3 || ssCount != 4 {
		t.Fatalf("unexpected descriptor counts: fs=%d hs=%d ss=%d", fsCount, hsCount, ssCount)
	}

	// Walk all 10 descriptors sequentially from offset 24
	off := 24
	readDesc := func() []byte {
		if off >= len(descs) {
			t.Fatalf("unexpected EOF at offset %d", off)
		}
		l := int(descs[off])
		if l < 2 || off+l > len(descs) {
			t.Fatalf("invalid descriptor bLength=%d at offset %d", l, off)
		}
		d := descs[off : off+l]
		off += l
		return d
	}

	for speedIdx, wantInterval := range []byte{1, 4, 4} {
		intf := readDesc()
		if intf[1] != usbDTInterface || intf[4] != 1 || intf[5] != usbClassHID {
			t.Fatalf("speed %d bad interface desc: %x", speedIdx, intf)
		}
		hid := readDesc()
		if hid[0] != 9 || hid[1] != hidDTHid || hid[2] != 0x11 || hid[3] != 0x01 || hid[6] != hidDTReport {
			t.Fatalf("speed %d bad HID class desc: %x", speedIdx, hid)
		}
		if gotLen := binary.LittleEndian.Uint16(hid[7:9]); gotLen != rdLen {
			t.Fatalf("speed %d HID report desc len = %d, want %d", speedIdx, gotLen, rdLen)
		}
		ep := readDesc()
		if ep[1] != usbDTEndpoint || ep[2] != 0x81 || ep[3] != 0x03 || binary.LittleEndian.Uint16(ep[4:6]) != 64 || ep[6] != wantInterval {
			t.Fatalf("speed %d bad Interrupt IN endpoint: %x (want interval %d)", speedIdx, ep, wantInterval)
		}
		if speedIdx == 2 {
			comp := readDesc()
			if comp[0] != 6 || comp[1] != usbDTSSComp || binary.LittleEndian.Uint16(comp[4:6]) != 64 {
				t.Fatalf("bad SS companion desc: %x", comp)
			}
		}
	}
	if off != len(descs) {
		t.Fatalf("trailing descriptor bytes: off=%d len=%d", off, len(descs))
	}
}

func TestTouchWireParserRoundTripAndStreamServer(t *testing.T) {
	// 1. Multitouch 5-finger round-trip
	inMT := TouchFrame{
		FrameType:    touchFrameMultitouch,
		Buttons:      0x03,
		ContactCount: 2,
		Flags:        0,
		ScanTime:     0xBEEF,
		Contacts: [touchMaxContacts]TouchContact{
			{ID: 4, TipDown: true, Confidence: true, Pressure: 180, X: 1024, Y: 3072},
			{ID: 7, TipDown: false, Confidence: true, Pressure: 0, X: 4095, Y: 12},
		},
	}
	rawMT := marshalTouchFrame(inMT)
	outMT, err := parseTouchFrame(rawMT[:])
	if err != nil {
		t.Fatalf("parseTouchFrame MT: %v", err)
	}
	if outMT != inMT {
		t.Fatalf("MT round-trip mismatch:\ngot:  %+v\nwant: %+v", outMT, inMT)
	}

	// 2. Relative mouse round-trip
	inMouse := TouchFrame{
		FrameType:  touchFrameMouse,
		Buttons:    0x02,
		MouseDX:    -42,
		MouseDY:    77,
		MouseWheel: -1,
	}
	rawMouse := marshalTouchFrame(inMouse)
	outMouse, err := parseTouchFrame(rawMouse[:])
	if err != nil {
		t.Fatalf("parseTouchFrame mouse: %v", err)
	}
	if outMouse != inMouse {
		t.Fatalf("Mouse round-trip mismatch:\ngot:  %+v\nwant: %+v", outMouse, inMouse)
	}

	// 3. Release frame round-trip
	inRel := TouchFrame{FrameType: touchFrameRelease, ScanTime: 0x0042}
	rawRel := marshalTouchFrame(inRel)
	outRel, err := parseTouchFrame(rawRel[:])
	if err != nil {
		t.Fatalf("parseTouchFrame release: %v", err)
	}
	if outRel.FrameType != touchFrameRelease || outRel.Buttons != 0 || outRel.ContactCount != 0 || outRel.ScanTime != 0x0042 {
		t.Fatalf("Release round-trip mismatch: %+v", outRel)
	}

	// 4. Reject invalid size / unknown frame type
	if _, err := parseTouchFrame([]byte{1, 2, 3}); err == nil {
		t.Fatalf("expected error on short frame")
	}
	bad := make([]byte, touchFrameSize)
	bad[0] = 0x99
	if _, err := parseTouchFrame(bad); err == nil {
		t.Fatalf("expected error on unknown frame type")
	}

	// 5. End-to-end TCP auth + 36B frame dispatch + automatic disconnect release report!
	tokPath := filepath.Join(t.TempDir(), ".rpc_token")
	const secret = "ghostport-test-secret-token-1234"
	if err := os.WriteFile(tokPath, []byte(secret+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	prof := newPtpProfile()
	prof.HandleSetReport(hidReportTypeFeature, ptpReportIDInputMode, []byte{0x05, 0x03})

	var mu sync.Mutex
	var reports [][]byte
	reportCh := make(chan []byte, 8)

	eng := newHidEngine(-1, -1, prof, tokPath, false)
	eng.enabled.Store(true)
	eng.writeReportFn = func(pkt []byte) error {
		cp := append([]byte(nil), pkt...)
		mu.Lock()
		reports = append(reports, cp)
		mu.Unlock()
		reportCh <- cp
		return nil
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		eng.stopping.Store(true)
		_ = ln.Close()
	}()
	go eng.runStreamLoop(ln)

	// 5a. Wrong token must be rejected with ERR\n
	badConn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = badConn.Write([]byte("wrong-token\n"))
	badReply, _ := bufio.NewReader(badConn).ReadString('\n')
	_ = badConn.Close()
	if badReply != "ERR\n" {
		t.Fatalf("expected ERR\\n on wrong token, got %q", badReply)
	}

	// 5b. Valid token receives OK\n, forwards 36B frame, and emits release on disconnect
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = conn.Write([]byte(secret + "\n"))
	okReply, err := bufio.NewReader(conn).ReadString('\n')
	if err != nil || okReply != "OK\n" {
		t.Fatalf("expected OK\\n on valid token, got %q (err=%v)", okReply, err)
	}

	if _, err := conn.Write(rawMT[:]); err != nil {
		t.Fatal(err)
	}
	// First packet: 30-byte PTP report (ID 0x01, cnt=2, clickpad btn=1)
	select {
	case pkt := <-reportCh:
		if len(pkt) != ptpInputReportSize || pkt[0] != ptpReportIDTouch || pkt[28] != 2 || pkt[29] != 1 {
			t.Fatalf("unexpected PTP report from TCP stream: len=%d id=%d cnt=%d btn=%d", len(pkt), pkt[0], pkt[28], pkt[29])
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for PTP report")
	}
	// Second packet: 5-byte Mouse report forwarding dedicated right-click button (bit 1)
	select {
	case pkt := <-reportCh:
		if len(pkt) != ptpMouseReportSize || pkt[0] != ptpReportIDMouse || pkt[1] != 0x02 {
			t.Fatalf("unexpected Mouse button report from TCP stream: %x", pkt)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for right-click Mouse report")
	}

	// Close client -> engine MUST emit clean all-released zero-contact PTP + Mouse reports!
	_ = conn.Close()
	select {
	case relPkt := <-reportCh:
		if len(relPkt) != ptpInputReportSize || relPkt[0] != ptpReportIDTouch || relPkt[28] != 0 || relPkt[29] != 0 {
			t.Fatalf("expected clean all-released PTP report on disconnect, got %x", relPkt)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for automatic disconnect PTP release report")
	}
	select {
	case relMouse := <-reportCh:
		if len(relMouse) != ptpMouseReportSize || relMouse[0] != ptpReportIDMouse || relMouse[1] != 0 {
			t.Fatalf("expected clean all-released Mouse report on disconnect, got %x", relMouse)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for automatic disconnect Mouse release report")
	}
}

func TestAppleAndPtpTapToClickSequences(t *testing.T) {
	// 1. Apple MT2: 2-finger tap right-click when finger 1 briefly lifted before ACTION_UP
	//    must emit a clean Start/Active lead-in (btn=0, p=5) followed by Clickpad press (btn=1, p=120),
	//    then a 3-packet lift-off on release.
	a := newAppleProfile()
	if !a.HandleSetReport(hidReportTypeFeature, 0x02, []byte{0x02, 0x01}) {
		t.Fatalf("Apple MT activation failed")
	}
	// Finger 0 touches down
	_ = a.EncodeFrame(TouchFrame{
		FrameType:    touchFrameMultitouch,
		ContactCount: 1,
		Contacts:     [touchMaxContacts]TouchContact{{ID: 0, TipDown: true, Confidence: true, X: 1800, Y: 2048}},
	})
	// 2-finger tap right-click arrives with Buttons=0x02 while finger 1 is not active yet
	rcOut := a.EncodeFrame(TouchFrame{
		FrameType:    touchFrameMultitouch,
		Buttons:      0x02,
		ContactCount: 2,
		Contacts: [touchMaxContacts]TouchContact{
			{ID: 0, TipDown: true, Confidence: true, X: 1800, Y: 2048},
			{ID: 1, TipDown: true, Confidence: true, X: 2300, Y: 2048},
		},
	})
	if len(rcOut) != 2 {
		t.Fatalf("expected 2-packet Apple lead-in + clickpad press, got %d pkts", len(rcOut))
	}
	if rcOut[0][1] != 0 || rcOut[0][7] != 0x03 || len(rcOut[0]) != appleMTHeaderSize+2*appleMTFingerSize {
		t.Fatalf("unexpected Apple lead-in packet: len=%d hdr=%x", len(rcOut[0]), rcOut[0][:12])
	}
	if rcOut[1][1] != 1 || rcOut[1][7] != 0x03 || rcOut[1][12+7] != 120 || rcOut[1][21+7] != 120 {
		t.Fatalf("unexpected Apple clickpad press packet: btn=%d active=%x p0=%d p1=%d",
			rcOut[1][1], rcOut[1][7], rcOut[1][12+7], rcOut[1][21+7])
	}
	// Release & lift -> exact 3-packet VoodooInput lift sequence
	rcLift := a.EncodeFrame(TouchFrame{
		FrameType:    touchFrameMultitouch,
		Buttons:      0x00,
		ContactCount: 2,
		Contacts: [touchMaxContacts]TouchContact{
			{ID: 0, TipDown: false, Confidence: true, X: 1800, Y: 2048},
			{ID: 1, TipDown: false, Confidence: true, X: 2300, Y: 2048},
		},
	})
	if len(rcLift) != 3 || rcLift[0][1] != 0 || rcLift[0][7] != 0x02 || len(rcLift[2]) != appleMTHeaderSize {
		t.Fatalf("expected 3-packet Apple right-click lift, got %d pkts", len(rcLift))
	}

	// 2. Apple button-only right-click (dedicated UI Right button) emits lead-in + click and 3-packet lift on release
	btnDown := a.EncodeFrame(TouchFrame{FrameType: touchFrameMouse, Buttons: 0x02})
	if len(btnDown) != 2 || btnDown[0][1] != 0 || btnDown[1][1] != 1 {
		t.Fatalf("expected 2-packet Apple synthetic right button press, got %d pkts", len(btnDown))
	}
	btnUp := a.EncodeFrame(TouchFrame{FrameType: touchFrameMouse, Buttons: 0x00})
	if len(btnUp) != 3 || btnUp[0][1] != 0 || btnUp[0][7] != 0x02 || len(btnUp[2]) != appleMTHeaderSize {
		t.Fatalf("expected 3-packet Apple synthetic right button lift, got %d pkts", len(btnUp))
	}

	// 3. PTP Native Mode: 2-finger tap right-click with Confidence=false cancels native PTP tap
	//    and delivers a clean single Mouse TLC Right Click (0x02 -> 0x00)
	p := newPtpProfile()
	if !p.HandleSetReport(hidReportTypeFeature, ptpReportIDInputMode, []byte{0x05, 0x03}) {
		t.Fatalf("PTP InputMode 0x03 failed")
	}
	ptpRcDown := p.EncodeFrame(TouchFrame{
		FrameType:    touchFrameMultitouch,
		Buttons:      0x02,
		ContactCount: 2,
		Contacts: [touchMaxContacts]TouchContact{
			{ID: 0, TipDown: true, Confidence: false, X: 1800, Y: 2048},
			{ID: 1, TipDown: true, Confidence: false, X: 2300, Y: 2048},
		},
	})
	if len(ptpRcDown) != 2 {
		t.Fatalf("expected PTP cancel + Mouse right-down (2 pkts), got %d", len(ptpRcDown))
	}
	if (ptpRcDown[0][1]&0x01) != 0 || (ptpRcDown[0][6]&0x01) != 0 || ptpRcDown[0][29] != 0 {
		t.Fatalf("expected Confidence=0 and Clickpad=0 on PTP right-click cancel: c0=0x%02x c1=0x%02x btn=%d",
			ptpRcDown[0][1], ptpRcDown[0][6], ptpRcDown[0][29])
	}
	if ptpRcDown[1][0] != ptpReportIDMouse || ptpRcDown[1][1] != 0x02 {
		t.Fatalf("expected Mouse TLC Right Down (0x02), got %x", ptpRcDown[1])
	}
	ptpRcUp := p.EncodeFrame(TouchFrame{
		FrameType:    touchFrameMultitouch,
		Buttons:      0x00,
		ContactCount: 2,
		Contacts: [touchMaxContacts]TouchContact{
			{ID: 0, TipDown: false, Confidence: false, X: 1800, Y: 2048},
			{ID: 1, TipDown: false, Confidence: false, X: 2300, Y: 2048},
		},
	})
	if len(ptpRcUp) != 2 || ptpRcUp[1][0] != ptpReportIDMouse || ptpRcUp[1][1] != 0x00 {
		t.Fatalf("expected PTP lift + Mouse TLC Right Up (0x00), got %d pkts", len(ptpRcUp))
	}

	// 4. PTP Fallback Mouse Mode (iPadOS/BIOS/WinPE): 1-finger clickpad tap emits Mouse Left (0x01 -> 0x00)
	pFb := newPtpProfile()
	fbDown := pFb.EncodeFrame(TouchFrame{
		FrameType:    touchFrameMultitouch,
		Buttons:      0x01,
		ContactCount: 1,
		Contacts:     [touchMaxContacts]TouchContact{{ID: 0, TipDown: true, Confidence: true, X: 2048, Y: 2048}},
	})
	fbUp := pFb.EncodeFrame(TouchFrame{
		FrameType:    touchFrameMultitouch,
		Buttons:      0x00,
		ContactCount: 1,
		Contacts:     [touchMaxContacts]TouchContact{{ID: 0, TipDown: false, Confidence: true, X: 2048, Y: 2048}},
	})
	if len(fbDown) != 1 || fbDown[0][0] != ptpReportIDMouse || fbDown[0][1] != 0x01 {
		t.Fatalf("expected fallback Mouse Left Down, got %x", fbDown)
	}
	if len(fbUp) != 1 || fbUp[0][0] != ptpReportIDMouse || fbUp[0][1] != 0x00 {
		t.Fatalf("expected fallback Mouse Left Up, got %x", fbUp)
	}
}
