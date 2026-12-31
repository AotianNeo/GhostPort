package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

const (
	netWakeLockName      = "ghostport_net"
	netPolicyTableID     = "177"
	netRulePrefReturn    = "10350"
	netRulePrefLocal     = "10400"
	netRulePrefUpstream  = "10500"
	netIptChainNat       = "GHOSTPORT_NAT"
	netIptChainFwd       = "GHOSTPORT_FWD"
	netIptChainMss       = "GHOSTPORT_MSS"
	defaultNetGateway    = "192.168.177.1"
	defaultNetClient     = "192.168.177.2"
	defaultNetPrefixLen  = 24
	defaultNetDNSServers = "1.1.1.1,8.8.8.8"
)

// ==================== Net Engine Configuration & Live Status ====================

type netEngineConfig struct {
	Mode       string // "kernel", "ffs-rndis", "ffs-ncm"
	ProtoLabel string // "rndis" or "ncm" (used for status reporting in kernel mode)
	FfsDir     string
	FuncDir    string // optional ConfigFS function dir to dynamically read ifname after UDC bind
	Iface      string
	GatewayIP  net.IP
	ClientIP   net.IP
	SubnetMask net.IPMask
	PrefixLen  int
	SubnetCIDR string
	DNSServers []net.IP
	FollowVPN   bool
	ReadyFile   string
	StatusFile  string
	ControlFile string
	Verbose     bool
}

func loadNetControlFollowVPN(path string) (bool, bool) {
	if strings.TrimSpace(path) == "" {
		return false, false
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return false, false
	}
	var payload struct {
		FollowVPN *bool `json:"follow_vpn"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil || payload.FollowVPN == nil {
		return false, false
	}
	return *payload.FollowVPN, true
}

type netLiveStatus struct {
	Mode       string `json:"mode"`
	Backend    string `json:"backend"`
	Iface      string `json:"iface"`
	GatewayIP  string `json:"gateway_ip"`
	ClientIP   string `json:"client_ip"`
	DHCPPort67 bool   `json:"dhcp_port67"`
	Upstream   string `json:"upstream"`
	UpstreamGW string `json:"upstream_gw"`
	ViaVPN     bool   `json:"via_vpn"`
	FollowVPN  bool   `json:"follow_vpn"`
	LinkUp     bool   `json:"link_up"`
	UpdatedAt  int64  `json:"updated_at"`
}

func isValidLinuxIfaceName(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || len(s) > 15 {
		return false
	}
	if strings.ContainsAny(s, " \t\r\n()%/:") {
		return false
	}
	return true
}

func resolveKernelIfaceFromFuncDir(funcDir, fallback string) string {
	if funcDir != "" {
		if raw, err := os.ReadFile(funcDir + "/ifname"); err == nil {
			cand := strings.TrimSpace(string(raw))
			if isValidLinuxIfaceName(cand) {
				if _, err := net.InterfaceByName(cand); err == nil {
					return cand
				}
			}
		}
	}
	if isValidLinuxIfaceName(fallback) {
		if _, err := net.InterfaceByName(fallback); err == nil {
			return fallback
		}
	}
	return ""
}

func parseNetConfig(mode, protoLabel, ffsDir, funcDir, iface, gwStr, clientStr string, prefix int, dnsCSV string, followVPN bool, readyFile, statusFile, controlFile string, verbose bool) (*netEngineConfig, error) {
	if gwStr == "" {
		gwStr = defaultNetGateway
	}
	if clientStr == "" {
		clientStr = defaultNetClient
	}
	if prefix <= 0 || prefix > 30 {
		prefix = defaultNetPrefixLen
	}
	gw := net.ParseIP(strings.TrimSpace(gwStr)).To4()
	if gw == nil {
		return nil, fmt.Errorf("invalid --net-gateway %q", gwStr)
	}
	cli := net.ParseIP(strings.TrimSpace(clientStr)).To4()
	if cli == nil {
		return nil, fmt.Errorf("invalid --net-client %q", clientStr)
	}
	mask := net.CIDRMask(prefix, 32)
	netIP := gw.Mask(mask)
	cidr := fmt.Sprintf("%s/%d", netIP.String(), prefix)

	if strings.TrimSpace(dnsCSV) == "" {
		dnsCSV = defaultNetDNSServers
	}
	var dnsList []net.IP
	for _, raw := range strings.Split(dnsCSV, ",") {
		if ip := net.ParseIP(strings.TrimSpace(raw)).To4(); ip != nil {
			dnsList = append(dnsList, ip)
		}
	}
	if len(dnsList) == 0 {
		dnsList = []net.IP{net.IPv4(1, 1, 1, 1), net.IPv4(8, 8, 8, 8)}
	}

	if !isValidLinuxIfaceName(iface) {
		iface = "usb0"
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	if protoLabel == "" {
		if strings.Contains(mode, "ncm") {
			protoLabel = "ncm"
		} else {
			protoLabel = "rndis"
		}
	}
	return &netEngineConfig{
		Mode:       mode,
		ProtoLabel: strings.ToLower(strings.TrimSpace(protoLabel)),
		FfsDir:     ffsDir,
		FuncDir:    strings.TrimSpace(funcDir),
		Iface:      iface,
		GatewayIP:  gw,
		ClientIP:   cli,
		SubnetMask: mask,
		PrefixLen:  prefix,
		SubnetCIDR: cidr,
		DNSServers: dnsList,
		FollowVPN:   followVPN,
		ReadyFile:   readyFile,
		StatusFile:  statusFile,
		ControlFile: strings.TrimSpace(controlFile),
		Verbose:     verbose,
	}, nil
}

// ==================== Pure Go DHCPv4 Server ====================

const (
	dhcpOpBootRequest = 1
	dhcpOpBootReply   = 2
	dhcpHTypeEthernet = 1
	dhcpMagicCookie   = 0x63825363

	dhcpMsgDiscover = 1
	dhcpMsgOffer    = 2
	dhcpMsgRequest  = 3
	dhcpMsgDecline  = 4
	dhcpMsgAck      = 5
	dhcpMsgNak      = 6
	dhcpMsgRelease  = 7
	dhcpMsgInform   = 8

	dhcpOptSubnetMask   = 1
	dhcpOptRouter       = 3
	dhcpOptDNS          = 6
	dhcpOptBroadcast    = 28
	dhcpOptRequestedIP  = 50
	dhcpOptLeaseTime    = 51
	dhcpOptMsgType      = 53
	dhcpOptServerID     = 54
	dhcpOptRenewalTime  = 58
	dhcpOptRebindTime   = 59
	dhcpOptEnd          = 255
	dhcpFlagBroadcast   = 0x8000
	dhcpMinPacketLength = 240
)

type dhcpPacket struct {
	Op      byte
	HType   byte
	HLen    byte
	Hops    byte
	XID     uint32
	Secs    uint16
	Flags   uint16
	CIAddr  net.IP
	YIAddr  net.IP
	SIAddr  net.IP
	GIAddr  net.IP
	CHAddr  [16]byte
	MsgType byte
	ReqIP   net.IP
	SrvID   net.IP
}

func parseDHCPv4(raw []byte) (*dhcpPacket, error) {
	if len(raw) < dhcpMinPacketLength {
		return nil, fmt.Errorf("short dhcp packet: %d", len(raw))
	}
	if binary.BigEndian.Uint32(raw[236:240]) != dhcpMagicCookie {
		return nil, fmt.Errorf("invalid dhcp magic cookie")
	}
	p := &dhcpPacket{
		Op:     raw[0],
		HType:  raw[1],
		HLen:   raw[2],
		Hops:   raw[3],
		XID:    binary.BigEndian.Uint32(raw[4:8]),
		Secs:   binary.BigEndian.Uint16(raw[8:10]),
		Flags:  binary.BigEndian.Uint16(raw[10:12]),
		CIAddr: net.IP(append([]byte(nil), raw[12:16]...)),
		YIAddr: net.IP(append([]byte(nil), raw[16:20]...)),
		SIAddr: net.IP(append([]byte(nil), raw[20:24]...)),
		GIAddr: net.IP(append([]byte(nil), raw[24:28]...)),
	}
	copy(p.CHAddr[:], raw[28:44])

	i := 240
	for i < len(raw) {
		code := raw[i]
		i++
		if code == 0 {
			continue
		}
		if code == dhcpOptEnd {
			break
		}
		if i >= len(raw) {
			break
		}
		optLen := int(raw[i])
		i++
		if i+optLen > len(raw) {
			break
		}
		val := raw[i : i+optLen]
		i += optLen
		switch code {
		case dhcpOptMsgType:
			if optLen >= 1 {
				p.MsgType = val[0]
			}
		case dhcpOptRequestedIP:
			if optLen == 4 {
				p.ReqIP = net.IP(append([]byte(nil), val...))
			}
		case dhcpOptServerID:
			if optLen == 4 {
				p.SrvID = net.IP(append([]byte(nil), val...))
			}
		}
	}
	return p, nil
}

func computeBroadcastIP(ip net.IP, mask net.IPMask) net.IP {
	v4 := ip.To4()
	if v4 == nil || len(mask) != 4 {
		return net.IPv4bcast
	}
	return net.IPv4(
		v4[0]|^mask[0],
		v4[1]|^mask[1],
		v4[2]|^mask[2],
		v4[3]|^mask[3],
	)
}

func buildDHCPv4Reply(req *dhcpPacket, replyType byte, cfg *netEngineConfig) []byte {
	buf := make([]byte, 300)
	buf[0] = dhcpOpBootReply
	buf[1] = dhcpHTypeEthernet
	buf[2] = 6
	buf[3] = 0
	binary.BigEndian.PutUint32(buf[4:8], req.XID)
	binary.BigEndian.PutUint16(buf[8:10], 0)
	binary.BigEndian.PutUint16(buf[10:12], req.Flags)
	if replyType == dhcpMsgInform || (replyType == dhcpMsgAck && req.MsgType == dhcpMsgInform) {
		copy(buf[12:16], req.CIAddr.To4())
	} else if replyType != dhcpMsgNak {
		// RFC 2131: preserve ciaddr during RENEWING/REBINDING ACK so strict clients (iPadOS/macOS) accept it
		if replyType == dhcpMsgAck && req.CIAddr != nil && !req.CIAddr.IsUnspecified() && req.CIAddr.Equal(cfg.ClientIP) {
			copy(buf[12:16], req.CIAddr.To4())
		}
		copy(buf[16:20], cfg.ClientIP.To4())
	}
	copy(buf[20:24], cfg.GatewayIP.To4())
	copy(buf[24:28], req.GIAddr.To4())
	copy(buf[28:44], req.CHAddr[:])
	binary.BigEndian.PutUint32(buf[236:240], dhcpMagicCookie)

	opts := buf[:240]
	appendOpt := func(code byte, data ...byte) {
		opts = append(opts, code, byte(len(data)))
		opts = append(opts, data...)
	}

	appendOpt(dhcpOptMsgType, replyType)
	appendOpt(dhcpOptServerID, cfg.GatewayIP.To4()...)
	if replyType != dhcpMsgNak {
		appendOpt(dhcpOptSubnetMask, cfg.SubnetMask...)
		bcast := computeBroadcastIP(cfg.GatewayIP, cfg.SubnetMask).To4()
		appendOpt(dhcpOptBroadcast, bcast...)
		appendOpt(dhcpOptRouter, cfg.GatewayIP.To4()...)
		var dnsBytes []byte
		for _, ip := range cfg.DNSServers {
			if v4 := ip.To4(); v4 != nil {
				dnsBytes = append(dnsBytes, v4...)
			}
		}
		if len(dnsBytes) > 0 {
			appendOpt(dhcpOptDNS, dnsBytes...)
		}
		if req.MsgType != dhcpMsgInform {
			var u32 [4]byte
			// 24h lease for point-to-point USB links avoids unnecessary 30-min T1 churn on sleeping iPad/Mac hosts
			binary.BigEndian.PutUint32(u32[:], 86400)
			appendOpt(dhcpOptLeaseTime, u32[:]...)
			binary.BigEndian.PutUint32(u32[:], 43200)
			appendOpt(dhcpOptRenewalTime, u32[:]...)
			binary.BigEndian.PutUint32(u32[:], 75600)
			appendOpt(dhcpOptRebindTime, u32[:]...)
		}
	}
	opts = append(opts, dhcpOptEnd)
	for len(opts) < 300 {
		opts = append(opts, 0)
	}
	return opts
}

func handleDHCPv4Request(raw []byte, cfg *netEngineConfig) (reply []byte, dstIP net.IP, ok bool) {
	req, err := parseDHCPv4(raw)
	if err != nil || req.Op != dhcpOpBootRequest {
		return nil, nil, false
	}

	var replyType byte
	switch req.MsgType {
	case dhcpMsgDiscover:
		replyType = dhcpMsgOffer
	case dhcpMsgRequest:
		if req.SrvID != nil && !req.SrvID.Equal(cfg.GatewayIP) {
			return nil, nil, false
		}
		if req.ReqIP != nil && !req.ReqIP.Equal(cfg.ClientIP) {
			// Politely NAK stale IP from another subnet so Windows/macOS immediately sends fresh DISCOVER!
			replyType = dhcpMsgNak
		} else if req.ReqIP == nil && req.CIAddr != nil && !req.CIAddr.IsUnspecified() && !req.CIAddr.Equal(cfg.ClientIP) {
			replyType = dhcpMsgNak
		} else {
			replyType = dhcpMsgAck
		}
	case dhcpMsgInform:
		replyType = dhcpMsgAck
	case dhcpMsgRelease, dhcpMsgDecline:
		return nil, nil, false
	default:
		return nil, nil, false
	}

	out := buildDHCPv4Reply(req, replyType, cfg)
	// Broadcast reply whenever client sets BROADCAST flag, has no ciaddr yet, or on NAK.
	if replyType == dhcpMsgNak || (req.Flags&dhcpFlagBroadcast) != 0 || req.CIAddr == nil || req.CIAddr.IsUnspecified() {
		dstIP = net.IPv4bcast
	} else {
		dstIP = req.CIAddr.To4()
	}
	return out, dstIP, true
}

type dhcpServer struct {
	cfg     *netEngineConfig
	conn    *net.UDPConn
	running atomic.Bool
	stopCh  chan struct{}
	once    sync.Once
}

func startDHCPServer(cfg *netEngineConfig) (*dhcpServer, error) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, syscall.IPPROTO_UDP)
	if err != nil {
		return nil, fmt.Errorf("dhcp socket: %w", err)
	}
	syscall.CloseOnExec(fd)
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
	_ = syscall.SetsockoptInt(fd, syscall.SOL_SOCKET, syscall.SO_BROADCAST, 1)
	if err := bindSocketToDevice(fd, cfg.Iface); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("SO_BINDTODEVICE(%s): %w", cfg.Iface, err)
	}
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Port: 67}); err != nil {
		_ = syscall.Close(fd)
		return nil, fmt.Errorf("bind udp :67 on %s: %w", cfg.Iface, err)
	}

	f := os.NewFile(uintptr(fd), "dhcp-udp67")
	pc, err := net.FilePacketConn(f)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("FilePacketConn: %w", err)
	}
	uconn, ok := pc.(*net.UDPConn)
	if !ok {
		_ = pc.Close()
		return nil, fmt.Errorf("unexpected PacketConn type %T", pc)
	}

	s := &dhcpServer{
		cfg:    cfg,
		conn:   uconn,
		stopCh: make(chan struct{}),
	}
	s.running.Store(true)
	go s.serveLoop()
	log.Printf("[net-dhcp] listening on %s:67 (gw=%s, client=%s/%d, dns=%v)",
		cfg.Iface, cfg.GatewayIP, cfg.ClientIP, cfg.PrefixLen, cfg.DNSServers)
	return s, nil
}

func (s *dhcpServer) serveLoop() {
	buf := make([]byte, 1500)
	for s.running.Load() {
		_ = s.conn.SetReadDeadline(time.Now().Add(1 * time.Second))
		n, _, err := s.conn.ReadFromUDP(buf)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				continue
			}
			if !s.running.Load() {
				return
			}
			continue
		}
		reply, dstIP, ok := handleDHCPv4Request(buf[:n], s.cfg)
		if !ok {
			continue
		}
		dst := &net.UDPAddr{IP: dstIP, Port: 68}
		if _, werr := s.conn.WriteToUDP(reply, dst); werr != nil {
			// If unicast reply failed (e.g. stale ARP right after iPad/Mac USB resume), fall back to broadcast!
			if !dstIP.Equal(net.IPv4bcast) {
				bcastDst := &net.UDPAddr{IP: net.IPv4bcast, Port: 68}
				if _, berr := s.conn.WriteToUDP(reply, bcastDst); berr != nil {
					log.Printf("[net-dhcp] reply to %s (and broadcast fallback) failed: %v / %v", dst, werr, berr)
				} else if s.cfg.Verbose {
					log.Printf("[net-dhcp] unicast %s failed (%v); broadcast fallback succeeded", dst, werr)
				}
			} else {
				log.Printf("[net-dhcp] reply to %s failed: %v", dst, werr)
			}
		} else if s.cfg.Verbose {
			log.Printf("[net-dhcp] served reply type=%d -> %s (offer=%s)", reply[242], dst, s.cfg.ClientIP)
		}
	}
}

func (s *dhcpServer) Close() {
	s.once.Do(func() {
		s.running.Store(false)
		close(s.stopCh)
		if s.conn != nil {
			_ = s.conn.Close()
		}
	})
}

// ==================== Dynamic Upstream & Phone VPN Policy Router ====================

type upstreamTarget struct {
	Iface   string
	Gateway string
	ViaVPN  bool
}

func runToolQuiet(name string, args ...string) (string, error) {
	out, err := exec.Command(name, args...).CombinedOutput()
	return strings.TrimSpace(string(out)), err
}

func ipCmd(args ...string) (string, error) {
	return runToolQuiet("/system/bin/ip", args...)
}

func iptCmd(args ...string) (string, error) {
	// -w 2 avoids xtables lock contention with Android netd
	full := append([]string{"-w", "2"}, args...)
	return runToolQuiet("/system/bin/iptables", full...)
}

func configureIfaceIPv4(cfg *netEngineConfig) error {
	_ = os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0644)
	_ = os.WriteFile("/proc/sys/net/ipv4/conf/all/rp_filter", []byte("0\n"), 0644)
	_ = os.WriteFile("/proc/sys/net/ipv4/conf/"+cfg.Iface+"/rp_filter", []byte("0\n"), 0644)

	cidrAddr := fmt.Sprintf("%s/%d", cfg.GatewayIP.String(), cfg.PrefixLen)
	bcast := computeBroadcastIP(cfg.GatewayIP, cfg.SubnetMask).String()
	_, _ = ipCmd("addr", "flush", "dev", cfg.Iface)
	if out, err := ipCmd("addr", "replace", cidrAddr, "broadcast", bcast, "dev", cfg.Iface); err != nil {
		return fmt.Errorf("ip addr replace %s on %s: %v (%s)", cidrAddr, cfg.Iface, err, out)
	}
	if out, err := ipCmd("link", "set", "dev", cfg.Iface, "up"); err != nil {
		return fmt.Errorf("ip link set %s up: %v (%s)", cfg.Iface, err, out)
	}
	return nil
}

func ensureIfaceHasIPv4(cfg *netEngineConfig) bool {
	ifc, err := net.InterfaceByName(cfg.Iface)
	if err != nil {
		return false
	}
	isUp := (ifc.Flags & net.FlagUp) != 0
	addrs, _ := ifc.Addrs()
	hasIP := false
	for _, a := range addrs {
		if ipn, ok := a.(*net.IPNet); ok && ipn.IP.Equal(cfg.GatewayIP) {
			hasIP = true
			break
		}
	}
	if !isUp || !hasIP {
		_ = configureIfaceIPv4(cfg)
		return true
	}
	return true
}

func isVPNInterfaceName(name string) bool {
	n := strings.ToLower(name)
	return strings.HasPrefix(n, "tun") ||
		strings.HasPrefix(n, "wg") ||
		strings.HasPrefix(n, "tailscale") ||
		strings.HasPrefix(n, "ppp")
}

func isPhysicalUpstreamName(name string) bool {
	n := strings.ToLower(name)
	return strings.HasPrefix(n, "wlan") ||
		strings.HasPrefix(n, "eth") ||
		strings.HasPrefix(n, "rmnet") ||
		strings.HasPrefix(n, "ccmni") ||
		strings.HasPrefix(n, "seth") ||
		strings.HasPrefix(n, "wwan")
}

func upstreamPriority(name string) int {
	n := strings.ToLower(name)
	switch {
	case strings.HasPrefix(n, "wlan"):
		return 100
	case strings.HasPrefix(n, "eth"):
		return 90
	case strings.HasPrefix(n, "rmnet"), strings.HasPrefix(n, "ccmni"), strings.HasPrefix(n, "seth"), strings.HasPrefix(n, "wwan"):
		return 50
	default:
		return 10
	}
}

func parseDefaultRoutesOutput(raw, selfIface string) upstreamTarget {
	bestScore := -1
	var best upstreamTarget

	sc := bufio.NewScanner(strings.NewReader(raw))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if !strings.HasPrefix(line, "default ") {
			continue
		}
		fields := strings.Fields(line)
		var dev, gw, table string
		for i := 0; i < len(fields)-1; i++ {
			switch fields[i] {
			case "dev":
				dev = fields[i+1]
			case "via":
				gw = fields[i+1]
			case "table":
				table = fields[i+1]
			}
		}
		if dev == "" || dev == selfIface || table == netPolicyTableID {
			continue
		}
		if !isPhysicalUpstreamName(dev) {
			continue
		}
		score := upstreamPriority(dev)
		if gw != "" {
			score += 5
		}
		if score > bestScore {
			bestScore = score
			best = upstreamTarget{Iface: dev, Gateway: gw, ViaVPN: false}
		}
	}
	return best
}

func detectActiveUpstream(followVPN bool, selfIface string) upstreamTarget {
	// 1. Check active phone VPN interfaces (Clash, sing-box, v2rayNG, WireGuard, Tailscale)
	if followVPN {
		ifaces, err := net.Interfaces()
		if err == nil {
			for _, ifc := range ifaces {
				if ifc.Name == selfIface || (ifc.Flags&net.FlagUp) == 0 || (ifc.Flags&net.FlagLoopback) != 0 {
					continue
				}
				if !isVPNInterfaceName(ifc.Name) {
					continue
				}
				addrs, _ := ifc.Addrs()
				for _, a := range addrs {
					if ipn, ok := a.(*net.IPNet); ok {
						if v4 := ipn.IP.To4(); v4 != nil && !v4.IsLoopback() {
							return upstreamTarget{Iface: ifc.Name, Gateway: "", ViaVPN: true}
						}
					}
				}
			}
		}
	}

	// 2. Fall back to active physical upstream (Wi-Fi preferred over cellular)
	raw, err := ipCmd("-4", "route", "show", "table", "all")
	if err == nil && raw != "" {
		if target := parseDefaultRoutesOutput(raw, selfIface); target.Iface != "" {
			return target
		}
	}
	return upstreamTarget{}
}

type netRouter struct {
	cfg           *netEngineConfig
	mu            sync.Mutex
	current       upstreamTarget
	lastAuditTick time.Time
}

func newNetRouter(cfg *netEngineConfig) *netRouter {
	return &netRouter{cfg: cfg}
}

func (r *netRouter) SetupBaseRules() {
	// Ensure clean dedicated chains so shutdown leaves zero residue
	_, _ = iptCmd("-t", "nat", "-N", netIptChainNat)
	if _, err := iptCmd("-t", "nat", "-C", "POSTROUTING", "-j", netIptChainNat); err != nil {
		_, _ = iptCmd("-t", "nat", "-I", "POSTROUTING", "1", "-j", netIptChainNat)
	}
	_, _ = iptCmd("-N", netIptChainFwd)
	if _, err := iptCmd("-C", "FORWARD", "-j", netIptChainFwd); err != nil {
		_, _ = iptCmd("-I", "FORWARD", "1", "-j", netIptChainFwd)
	}
	_, _ = iptCmd("-t", "mangle", "-N", netIptChainMss)
	if _, err := iptCmd("-t", "mangle", "-C", "FORWARD", "-j", netIptChainMss); err != nil {
		_, _ = iptCmd("-t", "mangle", "-I", "FORWARD", "1", "-j", netIptChainMss)
	}

	// Allow DHCP (67/68) and DNS (53) + local phone services on our USB interface
	_, _ = iptCmd("-D", "INPUT", "-i", r.cfg.Iface, "-j", "ACCEPT")
	_, _ = iptCmd("-I", "INPUT", "1", "-i", r.cfg.Iface, "-j", "ACCEPT")

	// Install high-priority policy rules above Android netd's VPN (12000) & tether (17000+) rules:
	//  - pref 10350: ANY return packet destined for 192.168.177.0/24 (including from tun0!) stays in main table
	//  - pref 10400: PC -> local phone subnet stays in main table (never enters VPN)
	//  - pref 10500: all other PC traffic uses dedicated table 177 (auto-tracks VPN or Wi-Fi/5G)
	_, _ = ipCmd("-4", "rule", "del", "pref", netRulePrefReturn)
	_, _ = ipCmd("-4", "rule", "del", "pref", netRulePrefLocal)
	_, _ = ipCmd("-4", "rule", "del", "pref", netRulePrefUpstream)
	_, _ = ipCmd("-4", "rule", "add", "pref", netRulePrefReturn, "to", r.cfg.SubnetCIDR, "lookup", "main")
	_, _ = ipCmd("-4", "rule", "add", "pref", netRulePrefLocal, "iif", r.cfg.Iface, "to", r.cfg.SubnetCIDR, "lookup", "main")
	_, _ = ipCmd("-4", "rule", "add", "pref", netRulePrefUpstream, "iif", r.cfg.Iface, "lookup", netPolicyTableID)
}

func (r *netRouter) SyncUpstream() upstreamTarget {
	return r.syncUpstream(false)
}

func (r *netRouter) ForceReapply() upstreamTarget {
	return r.syncUpstream(true)
}

// isRoutingIntact checks whether ip_forward, policy rules, table 177 default route,
// and iptables jump rules are still alive (Android netd / VPN tun0 rebuild / USB suspend
// can silently flush table 177 or reset ip_forward while keeping the same interface name!).
func (r *netRouter) isRoutingIntact(target upstreamTarget) bool {
	if fwd, err := os.ReadFile("/proc/sys/net/ipv4/ip_forward"); err != nil || strings.TrimSpace(string(fwd)) != "1" {
		return false
	}
	rules, err := ipCmd("-4", "rule", "show")
	if err != nil || !strings.Contains(rules, netRulePrefReturn+":") || !strings.Contains(rules, netRulePrefUpstream+":") {
		return false
	}
	if target.Iface != "" {
		tbl, err := ipCmd("-4", "route", "show", "table", netPolicyTableID)
		if err != nil || !strings.Contains(tbl, "default ") || !strings.Contains(tbl, target.Iface) {
			return false
		}
		if _, err := iptCmd("-t", "nat", "-C", "POSTROUTING", "-j", netIptChainNat); err != nil {
			return false
		}
		if _, err := iptCmd("-C", "FORWARD", "-j", netIptChainFwd); err != nil {
			return false
		}
	}
	return true
}

func (r *netRouter) syncUpstream(force bool) upstreamTarget {
	target := detectActiveUpstream(r.cfg.FollowVPN, r.cfg.Iface)
	r.mu.Lock()
	defer r.mu.Unlock()

	now := time.Now()
	needHeal := false
	if !force && target == r.current {
		// Audit rules/routes every 6s even when upstream name is unchanged (catches silent tun0 rebuild & netd flush)
		if now.Sub(r.lastAuditTick) < 6*time.Second {
			return target
		}
		r.lastAuditTick = now
		if r.isRoutingIntact(target) {
			return target
		}
		needHeal = true
		log.Printf("[net-route] detected dropped kernel route/iptables/ip_forward for %s; self-healing!", target.Iface)
	}
	r.lastAuditTick = now

	if force || needHeal {
		_ = os.WriteFile("/proc/sys/net/ipv4/ip_forward", []byte("1\n"), 0644)
		_ = os.WriteFile("/proc/sys/net/ipv4/conf/all/rp_filter", []byte("0\n"), 0644)
		_ = os.WriteFile("/proc/sys/net/ipv4/conf/"+r.cfg.Iface+"/rp_filter", []byte("0\n"), 0644)
		r.SetupBaseRules()
	}

	_, _ = iptCmd("-t", "nat", "-F", netIptChainNat)
	_, _ = iptCmd("-F", netIptChainFwd)
	_, _ = iptCmd("-t", "mangle", "-F", netIptChainMss)
	_, _ = ipCmd("-4", "route", "flush", "table", netPolicyTableID)

	if target.Iface != "" {
		// Keep local subnet route inside table 177 as well
		_, _ = ipCmd("-4", "route", "replace", r.cfg.SubnetCIDR, "dev", r.cfg.Iface, "proto", "kernel", "scope", "link", "src", r.cfg.GatewayIP.String(), "table", netPolicyTableID)
		if target.Gateway != "" {
			_, _ = ipCmd("-4", "route", "replace", "default", "via", target.Gateway, "dev", target.Iface, "table", netPolicyTableID)
		} else {
			_, _ = ipCmd("-4", "route", "replace", "default", "dev", target.Iface, "table", netPolicyTableID)
		}
		_, _ = iptCmd("-t", "nat", "-A", netIptChainNat, "-s", r.cfg.SubnetCIDR, "-o", target.Iface, "-j", "MASQUERADE")
		_, _ = iptCmd("-A", netIptChainFwd, "-i", r.cfg.Iface, "-o", target.Iface, "-j", "ACCEPT")
		_, _ = iptCmd("-A", netIptChainFwd, "-i", target.Iface, "-o", r.cfg.Iface, "-m", "state", "--state", "RELATED,ESTABLISHED", "-j", "ACCEPT")
		// Clamp TCP MSS on both directions so VPN tunnels (MTU 1280-1420) never stall TLS/HTTPS handshakes!
		_, _ = iptCmd("-t", "mangle", "-A", netIptChainMss, "-i", r.cfg.Iface, "-o", target.Iface, "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--clamp-mss-to-pmtu")
		_, _ = iptCmd("-t", "mangle", "-A", netIptChainMss, "-i", target.Iface, "-o", r.cfg.Iface, "-p", "tcp", "--tcp-flags", "SYN,RST", "SYN", "-j", "TCPMSS", "--clamp-mss-to-pmtu")
		if needHeal {
			log.Printf("[net-route] self-healed upstream -> dev=%s gw=%q viaVPN=%v (table %s)",
				target.Iface, target.Gateway, target.ViaVPN, netPolicyTableID)
		} else {
			log.Printf("[net-route] upstream switched -> dev=%s gw=%q viaVPN=%v (table %s)",
				target.Iface, target.Gateway, target.ViaVPN, netPolicyTableID)
		}
	} else if r.current.Iface != "" {
		log.Printf("[net-route] no active upstream (local-only bridge %s remains active)", r.cfg.SubnetCIDR)
	}

	r.current = target
	return target
}

func (r *netRouter) Cleanup() {
	_, _ = ipCmd("-4", "rule", "del", "pref", netRulePrefReturn)
	_, _ = ipCmd("-4", "rule", "del", "pref", netRulePrefLocal)
	_, _ = ipCmd("-4", "rule", "del", "pref", netRulePrefUpstream)
	_, _ = ipCmd("-4", "route", "flush", "table", netPolicyTableID)

	_, _ = iptCmd("-D", "INPUT", "-i", r.cfg.Iface, "-j", "ACCEPT")
	_, _ = iptCmd("-t", "nat", "-D", "POSTROUTING", "-j", netIptChainNat)
	_, _ = iptCmd("-t", "nat", "-F", netIptChainNat)
	_, _ = iptCmd("-t", "nat", "-X", netIptChainNat)

	_, _ = iptCmd("-D", "FORWARD", "-j", netIptChainFwd)
	_, _ = iptCmd("-F", netIptChainFwd)
	_, _ = iptCmd("-X", netIptChainFwd)

	_, _ = iptCmd("-t", "mangle", "-D", "FORWARD", "-j", netIptChainMss)
	_, _ = iptCmd("-t", "mangle", "-F", netIptChainMss)
	_, _ = iptCmd("-t", "mangle", "-X", netIptChainMss)
}

func writeNetStatusFile(cfg *netEngineConfig, backend string, up upstreamTarget, dhcpAlive, linkUp bool) {
	if cfg.StatusFile == "" {
		return
	}
	st := netLiveStatus{
		Mode:       cfg.ProtoLabel,
		Backend:    backend,
		Iface:      cfg.Iface,
		GatewayIP:  cfg.GatewayIP.String(),
		ClientIP:   cfg.ClientIP.String(),
		DHCPPort67: dhcpAlive,
		Upstream:   up.Iface,
		UpstreamGW: up.Gateway,
		ViaVPN:     up.ViaVPN,
		FollowVPN:  cfg.FollowVPN,
		LinkUp:     linkUp,
		UpdatedAt:  time.Now().Unix(),
	}
	b, err := json.Marshal(st)
	if err != nil {
		return
	}
	tmp := cfg.StatusFile + ".tmp"
	if os.WriteFile(tmp, b, 0600) == nil {
		_ = os.Rename(tmp, cfg.StatusFile)
	}
}

// ==================== Main Unified Net Engine Entrypoint ====================

func runNetMode(cfg *netEngineConfig) {
	hardenProcess()
	netWL := newUSBWakeLock(netWakeLockName)
	defer netWL.Close()

	if v, ok := loadNetControlFollowVPN(cfg.ControlFile); ok {
		cfg.FollowVPN = v
	}

	reloadCh := make(chan struct{}, 1)
	usr1Ch := make(chan os.Signal, 4)
	signal.Notify(usr1Ch, syscall.SIGUSR1)
	go func() {
		for range usr1Ch {
			select {
			case reloadCh <- struct{}{}:
			default:
			}
		}
	}()

	var (
		fastDev      l2FastDev
		ffsStopper   func()
		backend      string
		ffsUSBActive atomic.Bool
	)
	usbEventCh := make(chan struct{}, 1)
	onFfsUSBActive := func(active bool, reason string) {
		ffsUSBActive.Store(active)
		netWL.SetActive(active, reason)
		select {
		case usbEventCh <- struct{}{}:
		default:
		}
	}

	switch cfg.Mode {
	case "kernel":
		backend = "kernel_" + cfg.ProtoLabel
		// In kernel mode, ghostport-engine is launched right before UDC bind, so the netdev
		// (e.g. ncm.gp0 -> usb0) may appear ~100ms after READY is written. Resolve immediately if already present.
		if resolved := resolveKernelIfaceFromFuncDir(cfg.FuncDir, cfg.Iface); resolved != "" {
			cfg.Iface = resolved
		}
	case "ffs-rndis":
		backend = "ffs_rndis"
		var err error
		fastDev, err = openFastL2Dev(cfg.Iface)
		if err != nil {
			log.Fatalf("[net] open fast L2 dev %q: %v", cfg.Iface, err)
		}
		cfg.Iface = fastDev.Name()
		stopper, err := startRndisFfsBridge(cfg.FfsDir, fastDev, cfg.Verbose, onFfsUSBActive)
		if err != nil {
			_ = fastDev.Close()
			log.Fatalf("[net] start FunctionFS RNDIS bridge: %v", err)
		}
		ffsStopper = stopper
	case "ffs-ncm":
		backend = "ffs_ncm"
		var err error
		fastDev, err = openFastL2Dev(cfg.Iface)
		if err != nil {
			log.Fatalf("[net] open fast L2 dev %q: %v", cfg.Iface, err)
		}
		cfg.Iface = fastDev.Name()
		stopper, err := startNcmFfsBridge(cfg.FfsDir, fastDev, cfg.Verbose, onFfsUSBActive)
		if err != nil {
			_ = fastDev.Close()
			log.Fatalf("[net] start FunctionFS NCM bridge: %v", err)
		}
		ffsStopper = stopper
	default:
		log.Fatalf("[net] unsupported --net-mode %q (expected kernel|ffs-rndis|ffs-ncm)", cfg.Mode)
	}

	var (
		ifaceConfigured bool
		dhcpSrv         *dhcpServer
		lastUp          upstreamTarget
		lastLinkOK      bool
		wasUSBActive    bool
	)
	router := newNetRouter(cfg)

	syncUSBState := func() (usbActive bool, becameActive bool) {
		if cfg.Mode == "kernel" {
			usbActive = isUSBHostAttachedDefault(cfg.Iface)
			if usbActive {
				netWL.SetActive(true, "usb_configured")
			} else {
				netWL.SetActive(false, "usb_disconnected")
			}
		} else {
			usbActive = ffsUSBActive.Load()
		}
		becameActive = usbActive && !wasUSBActive
		wasUSBActive = usbActive
		return usbActive, becameActive
	}

	syncControl := func() bool {
		if v, ok := loadNetControlFollowVPN(cfg.ControlFile); ok && v != cfg.FollowVPN {
			cfg.FollowVPN = v
			log.Printf("[net] reloaded follow_vpn=%v from %s", cfg.FollowVPN, cfg.ControlFile)
			return true
		}
		return false
	}

	setupForIface := func(forceRoute bool) (upstreamTarget, bool) {
		if cfg.Mode == "kernel" {
			if resolved := resolveKernelIfaceFromFuncDir(cfg.FuncDir, cfg.Iface); resolved != "" {
				if resolved != cfg.Iface {
					log.Printf("[net] resolved kernel netdev %q -> %q", cfg.Iface, resolved)
					cfg.Iface = resolved
					ifaceConfigured = false
				}
			} else {
				return upstreamTarget{}, false
			}
		}
		if !ifaceConfigured {
			if err := configureIfaceIPv4(cfg); err != nil {
				if cfg.Verbose {
					log.Printf("[net] configureIfaceIPv4(%s) pending: %v", cfg.Iface, err)
				}
				return upstreamTarget{}, false
			}
			router.SetupBaseRules()
			ifaceConfigured = true
			log.Printf("[net] interface %s configured (%s/%d) and policy rules armed", cfg.Iface, cfg.GatewayIP, cfg.PrefixLen)
		}
		linkOK := ensureIfaceHasIPv4(cfg)
		if dhcpSrv == nil && linkOK {
			if ds, err := startDHCPServer(cfg); err == nil {
				dhcpSrv = ds
			} else if cfg.Verbose {
				log.Printf("[net] DHCP bind pending on %s: %v", cfg.Iface, err)
			}
		}
		var up upstreamTarget
		if forceRoute {
			up = router.ForceReapply()
		} else {
			up = router.SyncUpstream()
		}
		lastUp = up
		lastLinkOK = linkOK
		return up, linkOK
	}

	usbActive, _ := syncUSBState()
	up, linkOK := setupForIface(false)
	writeNetStatusFile(cfg, backend, up, dhcpSrv != nil, linkOK)
	if cfg.ReadyFile != "" {
		_ = os.WriteFile(cfg.ReadyFile, []byte("READY\n"), 0600)
	}
	log.Printf("GhostPort Self-Owned USB Net Engine ready (backend=%s, iface=%s, gw=%s/%d, client=%s, followVPN=%v, upstream=%s[vpn=%v], usbActive=%v)",
		backend, cfg.Iface, cfg.GatewayIP, cfg.PrefixLen, cfg.ClientIP, cfg.FollowVPN, up.Iface, up.ViaVPN, usbActive)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	// Fast 150ms poll initially until interface + DHCP are live (catches UDC bind within ~150ms!),
	// then steady 1500ms keeper & VPN upstream sync. While USB is disconnected and interface+DHCP
	// are already armed, skip expensive ip/iptables upstream audits so the SoC can stay asleep.
	fastTicker := time.NewTicker(150 * time.Millisecond)
	defer fastTicker.Stop()
	steadyTicker := time.NewTicker(1500 * time.Millisecond)
	defer steadyTicker.Stop()

	for {
		select {
		case <-fastTicker.C:
			usbActive, becameActive := syncUSBState()
			ctrlChanged := syncControl()
			if ifaceConfigured && dhcpSrv != nil {
				fastTicker.Stop()
				if !usbActive && !ctrlChanged {
					continue
				}
			}
			up, linkOK = setupForIface(becameActive || ctrlChanged)
			writeNetStatusFile(cfg, backend, up, dhcpSrv != nil, linkOK)
		case <-steadyTicker.C:
			usbActive, becameActive := syncUSBState()
			ctrlChanged := syncControl()
			if !usbActive && ifaceConfigured && dhcpSrv != nil && !ctrlChanged {
				continue
			}
			up, linkOK = setupForIface(becameActive || ctrlChanged)
			writeNetStatusFile(cfg, backend, up, dhcpSrv != nil, linkOK)
		case <-usbEventCh:
			usbActive, becameActive := syncUSBState()
			if usbActive || !ifaceConfigured || dhcpSrv == nil {
				up, linkOK = setupForIface(becameActive)
				writeNetStatusFile(cfg, backend, up, dhcpSrv != nil, linkOK)
			}
		case <-reloadCh:
			usbActive, becameActive := syncUSBState()
			if syncControl() {
				if usbActive || !ifaceConfigured || dhcpSrv == nil {
					up, linkOK = setupForIface(true)
				}
				writeNetStatusFile(cfg, backend, lastUp, dhcpSrv != nil, lastLinkOK)
			} else if becameActive {
				up, linkOK = setupForIface(true)
				writeNetStatusFile(cfg, backend, up, dhcpSrv != nil, linkOK)
			}
		case sig := <-sigCh:
			log.Printf("[net] received %v; shutting down self-owned net engine (%s)...", sig, backend)
			if dhcpSrv != nil {
				dhcpSrv.Close()
			}
			if ffsStopper != nil {
				ffsStopper()
			}
			router.Cleanup()
			if fastDev != nil {
				_ = fastDev.Close()
			}
			if cfg.ReadyFile != "" {
				_ = os.Remove(cfg.ReadyFile)
			}
			if cfg.StatusFile != "" {
				_ = os.Remove(cfg.StatusFile)
			}
			netWL.Close()
			os.Exit(0)
		}
	}
}

// buildFfsMSOSCompatDesc builds the exact Linux FunctionFS v2 Microsoft OS 1.0
// Extended Compat ID block (11-byte usb_os_desc_header + 24-byte usb_ext_compat_desc = 35 bytes).
func buildFfsMSOSCompatDesc(iface byte, compatID, subCompatID string) []byte {
	var buf bytes.Buffer
	// struct usb_os_desc_header (11 bytes packed):
	//   interface(1), dwLength(4)=35, bcdVersion(2)=0x0100, wIndex(2)=4, bCount(1)=1, Reserved(1)=0
	buf.WriteByte(iface)
	_ = binary.Write(&buf, binary.LittleEndian, uint32(11+24))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(0x0100)) // Linux f_fs.c expects 0x0100 in LE
	_ = binary.Write(&buf, binary.LittleEndian, uint16(4))      // Extended Compat ID
	buf.WriteByte(1)                                       // bCount = 1
	buf.WriteByte(0)                                       // Reserved = 0

	// struct usb_ext_compat_desc (24 bytes):
	//   bFirstInterfaceNumber(1), Reserved1(1)=1, CompatibleID(8), SubCompatibleID(8), Reserved2(6)=0
	buf.WriteByte(iface)
	buf.WriteByte(1)
	var cid [8]byte
	copy(cid[:], compatID)
	buf.Write(cid[:])
	var scid [8]byte
	copy(scid[:], subCompatID)
	buf.Write(scid[:])
	buf.Write([]byte{0, 0, 0, 0, 0, 0})
	return buf.Bytes()
}

// buildFfsStringsList encodes a FunctionFS v1/v2 strings table for en-US (0x0409).
func buildFfsStringsList(strs ...string) []byte {
	var body bytes.Buffer
	for _, s := range strs {
		body.WriteString(s)
		body.WriteByte(0)
	}
	totalLen := uint32(16 + 2 + body.Len())
	buf := make([]byte, 18, totalLen)
	binary.LittleEndian.PutUint32(buf[0:4], ffsStringsMagic)
	binary.LittleEndian.PutUint32(buf[4:8], totalLen)
	binary.LittleEndian.PutUint32(buf[8:12], uint32(len(strs)))
	binary.LittleEndian.PutUint32(buf[12:16], 1) // 1 language (0x0409)
	binary.LittleEndian.PutUint16(buf[16:18], 0x0409)
	buf = append(buf, body.Bytes()...)
	return buf
}

// parseFfsSetupEvent extracts standard fields from a 12-byte usb_functionfs_event.
func parseFfsSetupEvent(ev []byte) (reqType, req byte, wValue, wIndex, wLength uint16) {
	return ev[0], ev[1],
		binary.LittleEndian.Uint16(ev[2:4]),
		binary.LittleEndian.Uint16(ev[4:6]),
		binary.LittleEndian.Uint16(ev[6:8])
}

func stallEp0(ep0Fd int, reqType byte) {
	var dummy [1]byte
	if (reqType & 0x80) != 0 {
		_, _ = ep0SetupRead(ep0Fd, dummy[:])
	} else {
		_, _ = ep0SetupWrite(ep0Fd, dummy[:])
	}
}

// Unused helper guard if strconv needed elsewhere
var _ = strconv.Itoa
