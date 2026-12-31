package main

import (
	"bytes"
	"encoding/binary"
	"net"
	"testing"
)

func TestFunctionFSOSDescriptorsExactABI(t *testing.T) {
	// 1. Verify RNDIS FunctionFS v2 descriptors + MS OS "RNDIS"/"5162001"
	rndis := buildRndisFfsDescriptors()
	if got := binary.LittleEndian.Uint32(rndis[0:4]); got != ffsDescriptorsMagicV2 {
		t.Fatalf("rndis magic = %d, want %d", got, ffsDescriptorsMagicV2)
	}
	if got := int(binary.LittleEndian.Uint32(rndis[4:8])); got != len(rndis) {
		t.Fatalf("rndis length header = %d, actual len = %d", got, len(rndis))
	}
	if got := binary.LittleEndian.Uint32(rndis[8:12]); got != (ffsHasFSDesc | ffsHasHSDesc | ffsHasSSDesc | ffsHasMSOSDesc) {
		t.Fatalf("rndis flags = 0x%x, want 0x0f", got)
	}
	if got := binary.LittleEndian.Uint32(rndis[24:28]); got != 1 {
		t.Fatalf("rndis os_count = %d, want 1", got)
	}
	// Tail 35 bytes MUST be 11-byte usb_os_desc_header + 24-byte usb_ext_compat_desc
	osTail := rndis[len(rndis)-35:]
	if osTail[0] != 0 || binary.LittleEndian.Uint32(osTail[1:5]) != 35 ||
		binary.LittleEndian.Uint16(osTail[5:7]) != 0x0100 || binary.LittleEndian.Uint16(osTail[7:9]) != 4 ||
		osTail[9] != 1 || osTail[10] != 0 {
		t.Fatalf("invalid RNDIS usb_os_desc_header: %x", osTail[:11])
	}
	if !bytes.Equal(osTail[13:21], []byte("RNDIS\x00\x00\x00")) || !bytes.Equal(osTail[21:29], []byte("5162001\x00")) {
		t.Fatalf("unexpected RNDIS compat/subcompat IDs: %q / %q", osTail[13:21], osTail[21:29])
	}

	// 2. Verify NCM FunctionFS v2 descriptors + MS OS "WINNCM"
	ncm := buildNcmFfsDescriptors()
	if got := int(binary.LittleEndian.Uint32(ncm[4:8])); got != len(ncm) {
		t.Fatalf("ncm length header = %d, actual len = %d", got, len(ncm))
	}
	ncmTail := ncm[len(ncm)-35:]
	if !bytes.Equal(ncmTail[13:21], []byte("WINNCM\x00\x00")) {
		t.Fatalf("unexpected NCM compat ID: %q", ncmTail[13:21])
	}
}

func TestRndisControlHandshakeAndMultiPacketFraming(t *testing.T) {
	mac := [6]byte{0x02, 0x47, 0x50, 0x52, 0x4E, 0x02}
	p := newRndisProtocol(mac)
	if p.IsDataActive() {
		t.Fatalf("expected data inactive before INIT and SET_PACKET_FILTER")
	}

	// 1. RNDIS_MSG_INIT
	initMsg := make([]byte, 24)
	binary.LittleEndian.PutUint32(initMsg[0:4], rndisMsgInit)
	binary.LittleEndian.PutUint32(initMsg[4:8], 24)
	binary.LittleEndian.PutUint32(initMsg[8:12], 42)
	if !p.HandleControl(initMsg) {
		t.Fatalf("INIT should enqueue response")
	}
	initResp := p.PopResponse()
	if len(initResp) != 52 || binary.LittleEndian.Uint32(initResp[0:4]) != rndisMsgInitC ||
		binary.LittleEndian.Uint32(initResp[8:12]) != 42 || binary.LittleEndian.Uint32(initResp[12:16]) != rndisStatusSuccess {
		t.Fatalf("unexpected INIT_C response: len=%d", len(initResp))
	}

	// 2. RNDIS_MSG_QUERY for OID_802_3_CURRENT_ADDRESS
	qMsg := make([]byte, 28)
	binary.LittleEndian.PutUint32(qMsg[0:4], rndisMsgQuery)
	binary.LittleEndian.PutUint32(qMsg[4:8], 28)
	binary.LittleEndian.PutUint32(qMsg[8:12], 43)
	binary.LittleEndian.PutUint32(qMsg[12:16], oid8023CurrentAddress)
	if !p.HandleControl(qMsg) {
		t.Fatalf("QUERY should enqueue response")
	}
	qResp := p.PopResponse()
	if len(qResp) != 30 || binary.LittleEndian.Uint32(qResp[12:16]) != rndisStatusSuccess || !bytes.Equal(qResp[24:30], mac[:]) {
		t.Fatalf("unexpected QUERY_C MAC response: %x", qResp)
	}

	// 3. RNDIS_MSG_SET for OID_GEN_CURRENT_PACKET_FILTER
	setMsg := make([]byte, 32)
	binary.LittleEndian.PutUint32(setMsg[0:4], rndisMsgSet)
	binary.LittleEndian.PutUint32(setMsg[4:8], 32)
	binary.LittleEndian.PutUint32(setMsg[8:12], 44)
	binary.LittleEndian.PutUint32(setMsg[12:16], oidGenCurrentPacketFilter)
	binary.LittleEndian.PutUint32(setMsg[16:20], 4)
	binary.LittleEndian.PutUint32(setMsg[20:24], 20)
	binary.LittleEndian.PutUint32(setMsg[28:32], 0x0F)
	if !p.HandleControl(setMsg) {
		t.Fatalf("SET should enqueue response")
	}
	_ = p.PopResponse()
	if !p.IsDataActive() {
		t.Fatalf("expected data active after non-zero packet filter")
	}

	// 4. Multi-packet RNDIS_MSG_PACKET encode & decode round-trip + ZLP-avoidance pad check
	f1 := bytes.Repeat([]byte{0xAA}, 61)
	f2 := bytes.Repeat([]byte{0xBB}, 468) // deliberately test alignment & exact 64B boundary handling
	wire := encodeRndisPackets([][]byte{f1, f2})
	if len(wire)%64 == 0 {
		t.Fatalf("expected wire len (%d) not to be exact multiple of 64", len(wire))
	}
	decoded := decodeRndisPackets(wire)
	if len(decoded) != 2 || !bytes.Equal(decoded[0], f1) || !bytes.Equal(decoded[1], f2) {
		t.Fatalf("RNDIS multi-packet round-trip mismatch: got %d frames", len(decoded))
	}
}

func TestNcmNtb16MultiFrameRoundTrip(t *testing.T) {
	params := buildNcmNtbParameters()
	if len(params) != 28 || binary.LittleEndian.Uint16(params[0:2]) != 28 {
		t.Fatalf("invalid NTB params len=%d", len(params))
	}

	f1 := []byte("ethernet-frame-one-payload-0123456789")
	f2 := bytes.Repeat([]byte{0x5A}, 1500)
	f3 := []byte("short-arp-frame")
	ntb := encodeNcmNtb16(7, [][]byte{f1, f2, f3})
	got := decodeNcmNtb16(ntb)
	if len(got) != 3 || !bytes.Equal(got[0], f1) || !bytes.Equal(got[1], f2) || !bytes.Equal(got[2], f3) {
		t.Fatalf("NCM NTB16 multi-frame mismatch: got %d frames", len(got))
	}
}

func TestDHCPv4DiscoverRequestAndStaleIPNak(t *testing.T) {
	cfg, err := parseNetConfig("kernel", "ncm", "", "", "usb0", "192.168.177.1", "192.168.177.2", 24, "1.1.1.1,8.8.8.8", true, "", "", "", false)
	if err != nil {
		t.Fatalf("parseNetConfig: %v", err)
	}

	makeClientMsg := func(msgType byte, xid uint32, reqIP net.IP) []byte {
		b := make([]byte, 300)
		b[0] = dhcpOpBootRequest
		b[1] = dhcpHTypeEthernet
		b[2] = 6
		binary.BigEndian.PutUint32(b[4:8], xid)
		binary.BigEndian.PutUint16(b[10:12], dhcpFlagBroadcast)
		copy(b[28:34], []byte{0x02, 0x11, 0x22, 0x33, 0x44, 0x55})
		binary.BigEndian.PutUint32(b[236:240], dhcpMagicCookie)
		off := 240
		b[off], b[off+1], b[off+2] = dhcpOptMsgType, 1, msgType
		off += 3
		if reqIP != nil {
			b[off], b[off+1] = dhcpOptRequestedIP, 4
			copy(b[off+2:off+6], reqIP.To4())
			off += 6
		}
		b[off] = dhcpOptEnd
		return b
	}

	// 1. DISCOVER -> OFFER 192.168.177.2
	offerRaw, dst, ok := handleDHCPv4Request(makeClientMsg(dhcpMsgDiscover, 0x11223344, nil), cfg)
	if !ok || !dst.Equal(net.IPv4bcast) {
		t.Fatalf("DISCOVER failed: ok=%v dst=%v", ok, dst)
	}
	offer, err := parseDHCPv4(offerRaw)
	if err != nil || offer.MsgType != dhcpMsgOffer || !offer.YIAddr.Equal(net.IPv4(192, 168, 177, 2)) || offer.XID != 0x11223344 {
		t.Fatalf("unexpected OFFER: %+v err=%v", offer, err)
	}

	// 2. REQUEST matching IP -> ACK
	ackRaw, _, ok := handleDHCPv4Request(makeClientMsg(dhcpMsgRequest, 0x11223344, net.IPv4(192, 168, 177, 2)), cfg)
	if !ok {
		t.Fatalf("REQUEST should return ACK")
	}
	ack, err := parseDHCPv4(ackRaw)
	if err != nil || ack.MsgType != dhcpMsgAck || !ack.YIAddr.Equal(net.IPv4(192, 168, 177, 2)) {
		t.Fatalf("unexpected ACK: %+v err=%v", ack, err)
	}

	// 3. REQUEST stale IP from old Android subnet -> NAK so PC immediately re-discovers
	nakRaw, _, ok := handleDHCPv4Request(makeClientMsg(dhcpMsgRequest, 0x55667788, net.IPv4(10, 42, 0, 55)), cfg)
	if !ok {
		t.Fatalf("stale REQUEST should return NAK")
	}
	nak, err := parseDHCPv4(nakRaw)
	if err != nil || nak.MsgType != dhcpMsgNak {
		t.Fatalf("expected DHCPNAK, got %+v err=%v", nak, err)
	}
}

func TestParseDefaultRoutesPrefersWifiOverCellular(t *testing.T) {
	sample := `
default via 10.12.0.1 dev rmnet_data0 table 1024 proto static
default via 192.168.1.1 dev wlan0 table 1044 proto static
default dev usb0 table 177 proto static
`
	got := parseDefaultRoutesOutput(sample, "usb0")
	if got.Iface != "wlan0" || got.Gateway != "192.168.1.1" || got.ViaVPN {
		t.Fatalf("unexpected upstream: %+v", got)
	}
}
