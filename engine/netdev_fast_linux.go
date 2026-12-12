//go:build linux

package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// AF_PACKET / PACKET_MMAP (TPACKET_V2) Linux kernel ABI constants.
const (
	solPacket            = 263
	packetRxRing         = 5
	packetVersion        = 10
	packetTxRing         = 13
	packetLoss           = 14
	packetQdiscBypass    = 20
	packetIgnoreOutgoing = 23

	tpacketV2 = 1

	tpStatusKernel      uint32 = 0
	tpStatusUser        uint32 = 1 << 0
	tpStatusAvailable   uint32 = 0
	tpStatusSendRequest uint32 = 1 << 0
	tpStatusSending     uint32 = 1 << 1
	tpStatusWrongFormat uint32 = 1 << 2

	packetOutgoing = 4
	pollIn  int16  = 0x0001

	// Ring geometry: 2048B per frame, 64KB blocks (32 frames/block), 32 blocks = 1024 frames = 2 MiB per ring.
	mmapFrameSize = 2048
	mmapBlockSize = 65536
	mmapBlockNr   = 32
	mmapFrameNr   = (mmapBlockSize / mmapFrameSize) * mmapBlockNr // 1024 frames
	mmapRingBytes = mmapBlockSize * mmapBlockNr                   // 2 MiB
	tpacket2HdrLn = 32

	// Ethtool ioctl constants to disable veth virtual offloads (ensures valid IPv4/TCP/UDP checksums & <=MTU frames).
	siocEthtool  = 0x8946
	ethSetTxCsum = 0x00000017
	ethSetSg     = 0x00000019
	ethSetTso    = 0x0000001f
	ethSetGso    = 0x00000024
	ethSetGro    = 0x0000002c
)

type tpacketReq struct {
	BlockSize uint32
	BlockNr   uint32
	FrameSize uint32
	FrameNr   uint32
}

type tpacket2Hdr struct {
	TpStatus   uint32
	TpLen      uint32
	TpSnaplen  uint32
	TpMac      uint16
	TpNet      uint16
	TpSec      uint32
	TpNsec     uint32
	TpVlanTci  uint16
	TpVlanTpid uint16
	Pad        [4]byte
}

type ethtoolValue struct {
	Cmd  uint32
	Data uint32
}

type ifreqData struct {
	Name [16]byte
	Data uintptr
	Pad  [16]byte
}

type pollFd struct {
	Fd      int32
	Events  int16
	Revents int16
}

func htons(v uint16) uint16 {
	return (v << 8) | (v >> 8)
}

func disableNetdevOffloads(ifname string) {
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_DGRAM, 0)
	if err != nil {
		return
	}
	defer syscall.Close(fd)
	for _, cmd := range []uint32{ethSetTxCsum, ethSetTso, ethSetGso, ethSetSg, ethSetGro} {
		ev := ethtoolValue{Cmd: cmd, Data: 0}
		var ifr ifreqData
		copy(ifr.Name[:15], ifname)
		ifr.Data = uintptr(unsafe.Pointer(&ev))
		_, _, _ = syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), siocEthtool, uintptr(unsafe.Pointer(&ifr)))
	}
}

func setSockOptInt(fd, level, opt, val int) error {
	v := int32(val)
	_, _, errno := syscall.Syscall6(
		syscall.SYS_SETSOCKOPT,
		uintptr(fd),
		uintptr(level),
		uintptr(opt),
		uintptr(unsafe.Pointer(&v)),
		unsafe.Sizeof(v),
		0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func setSockOptReq(fd, level, opt int, req *tpacketReq) error {
	_, _, errno := syscall.Syscall6(
		syscall.SYS_SETSOCKOPT,
		uintptr(fd),
		uintptr(level),
		uintptr(opt),
		uintptr(unsafe.Pointer(req)),
		unsafe.Sizeof(*req),
		0,
	)
	if errno != 0 {
		return errno
	}
	return nil
}

func pollSingleFd(fd int, events int16, timeoutMs int) (int16, error) {
	pfd := pollFd{Fd: int32(fd), Events: events}
	var ts *linuxTimespec
	if timeoutMs >= 0 {
		ts = &linuxTimespec{
			Sec:  int64(timeoutMs / 1000),
			Nsec: int64(timeoutMs%1000) * 1_000_000,
		}
	}
	for {
		// SYS_PPOLL exists on arm64 & amd64 (linux/arm64 lacks legacy SYS_POLL).
		ret, _, errno := syscall.Syscall6(
			syscall.SYS_PPOLL,
			uintptr(unsafe.Pointer(&pfd)),
			1,
			uintptr(unsafe.Pointer(ts)),
			0,
			0,
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return 0, errno
		}
		if ret == 0 {
			return 0, nil
		}
		return pfd.Revents, nil
	}
}

type vethMmapDev struct {
	hostIf  string
	peerIf  string
	fd      int
	ring    []byte
	rxBase  int
	txBase  int
	rxIdx   int
	txIdx   int
	txMu    sync.Mutex
	closed  atomic.Bool
}

func openVethMmapDev(requestedName string) (*vethMmapDev, error) {
	if requestedName == "" {
		requestedName = "gpnet0"
	}
	hostIf := requestedName
	if len(hostIf) > 13 {
		hostIf = hostIf[:13]
	}
	peerIf := hostIf + "p"

	// Clean any stale leftover veth from a previous crash; if hostIf exists as non-veth (e.g. f_ncm usb0), pick gpnet0.
	_, _ = ipCmd("link", "del", "dev", hostIf)
	if _, err := ipCmd("link", "add", "dev", hostIf, "type", "veth", "peer", "name", peerIf); err != nil {
		if hostIf != "gpnet0" {
			hostIf = "gpnet0"
			peerIf = "gpnet0p"
			_, _ = ipCmd("link", "del", "dev", hostIf)
			if _, err2 := ipCmd("link", "add", "dev", hostIf, "type", "veth", "peer", "name", peerIf); err2 != nil {
				return nil, fmt.Errorf("ip link add veth %s<->%s: %w", hostIf, peerIf, err2)
			}
		} else {
			return nil, fmt.Errorf("ip link add veth %s<->%s: %w", hostIf, peerIf, err)
		}
	}

	cleanupVeth := func() {
		_, _ = ipCmd("link", "del", "dev", hostIf)
	}

	// Disable virtual offloads on BOTH ends so the kernel computes valid IPv4/TCP/UDP
	// checksums and never hands us >1500B GSO super-frames over veth.
	disableNetdevOffloads(hostIf)
	disableNetdevOffloads(peerIf)

	// Prevent Android netd / IPv6 SLAAC noise on the raw peer endpoint.
	_ = os.WriteFile("/proc/sys/net/ipv6/conf/"+peerIf+"/disable_ipv6", []byte("1"), 0644)
	_, _ = ipCmd("link", "set", "dev", hostIf, "txqueuelen", "2048")
	_, _ = ipCmd("link", "set", "dev", peerIf, "txqueuelen", "2048", "up")

	ifi, err := net.InterfaceByName(peerIf)
	if err != nil {
		cleanupVeth()
		return nil, fmt.Errorf("lookup peer %s: %w", peerIf, err)
	}

	fd, err := syscall.Socket(syscall.AF_PACKET, syscall.SOCK_RAW, int(htons(syscall.ETH_P_ALL)))
	if err != nil {
		cleanupVeth()
		return nil, fmt.Errorf("socket(AF_PACKET): %w", err)
	}
	syscall.CloseOnExec(fd)

	closeAll := func() {
		_ = syscall.Close(fd)
		cleanupVeth()
	}

	if err := setSockOptInt(fd, solPacket, packetVersion, tpacketV2); err != nil {
		closeAll()
		return nil, fmt.Errorf("setsockopt(PACKET_VERSION=V2): %w", err)
	}
	// Best-effort optimizations: bypass qdisc lock, skip bad TX frames, drop TX loopback in kernel.
	_ = setSockOptInt(fd, solPacket, packetQdiscBypass, 1)
	_ = setSockOptInt(fd, solPacket, packetLoss, 1)
	_ = setSockOptInt(fd, solPacket, packetIgnoreOutgoing, 1)

	req := tpacketReq{
		BlockSize: mmapBlockSize,
		BlockNr:   mmapBlockNr,
		FrameSize: mmapFrameSize,
		FrameNr:   mmapFrameNr,
	}
	if err := setSockOptReq(fd, solPacket, packetRxRing, &req); err != nil {
		closeAll()
		return nil, fmt.Errorf("setsockopt(PACKET_RX_RING): %w", err)
	}
	if err := setSockOptReq(fd, solPacket, packetTxRing, &req); err != nil {
		closeAll()
		return nil, fmt.Errorf("setsockopt(PACKET_TX_RING): %w", err)
	}

	// Single contiguous mmap: [0, mmapRingBytes) = RX ring, [mmapRingBytes, 2*mmapRingBytes) = TX ring.
	ring, err := syscall.Mmap(fd, 0, mmapRingBytes*2, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_SHARED)
	if err != nil {
		closeAll()
		return nil, fmt.Errorf("mmap(PACKET_MMAP 4MiB): %w", err)
	}

	sll := &syscall.SockaddrLinklayer{
		Protocol: htons(syscall.ETH_P_ALL),
		Ifindex:  ifi.Index,
	}
	if err := syscall.Bind(fd, sll); err != nil {
		_ = syscall.Munmap(ring)
		closeAll()
		return nil, fmt.Errorf("bind(AF_PACKET, %s): %w", peerIf, err)
	}

	return &vethMmapDev{
		hostIf: hostIf,
		peerIf: peerIf,
		fd:     fd,
		ring:   ring,
		rxBase: 0,
		txBase: mmapRingBytes,
	}, nil
}

func (d *vethMmapDev) Name() string { return d.hostIf }
func (d *vethMmapDev) Kind() string { return "veth_mmap" }

func (d *vethMmapDev) ReadBatch(timeoutMs int, fn func(frame []byte) bool) (int, error) {
	if d.closed.Load() {
		return 0, syscall.EBADF
	}

	// Fast check: if current ring slot already has a kernel-delivered frame, skip ppoll syscall!
	off := d.rxBase + d.rxIdx*mmapFrameSize
	statusPtr := (*uint32)(unsafe.Pointer(&d.ring[off]))
	if atomic.LoadUint32(statusPtr)&tpStatusUser == 0 {
		rev, err := pollSingleFd(d.fd, pollIn, timeoutMs)
		if err != nil {
			return 0, err
		}
		if rev&pollIn == 0 {
			return 0, nil
		}
	}

	consumed := 0
	for {
		off = d.rxBase + d.rxIdx*mmapFrameSize
		hdr := (*tpacket2Hdr)(unsafe.Pointer(&d.ring[off]))
		st := atomic.LoadUint32(&hdr.TpStatus)
		if st&tpStatusUser == 0 {
			break
		}

		// Defense-in-depth outgoing loopback filter (sockaddr_ll sits right after tpacket2_hdr at off+32;
		// sll_pkttype is at offset 10 within sockaddr_ll => off+42).
		pktType := d.ring[off+tpacket2HdrLn+10]
		if pktType == packetOutgoing {
			atomic.StoreUint32(&hdr.TpStatus, tpStatusKernel)
			d.rxIdx = (d.rxIdx + 1) % mmapFrameNr
			continue
		}

		macOff := int(hdr.TpMac)
		snapLen := int(hdr.TpSnaplen)
		if macOff >= tpacket2HdrLn && snapLen > 0 && macOff+snapLen <= mmapFrameSize {
			frame := d.ring[off+macOff : off+macOff+snapLen]
			if !fn(frame) {
				// Leave this frame in the ring unconsumed for the next ReadBatch call!
				break
			}
			consumed++
		}

		// Release barrier store so ARM64 guarantees frame read finished before handing slot back to kernel.
		atomic.StoreUint32(&hdr.TpStatus, tpStatusKernel)
		d.rxIdx = (d.rxIdx + 1) % mmapFrameNr
	}
	return consumed, nil
}

func (d *vethMmapDev) WriteBatch(frames [][]byte) (int, error) {
	if d.closed.Load() {
		return 0, syscall.EBADF
	}
	if len(frames) == 0 {
		return 0, nil
	}

	d.txMu.Lock()
	defer d.txMu.Unlock()

	queued := 0
	for _, f := range frames {
		if len(f) == 0 || tpacket2HdrLn+len(f) > mmapFrameSize {
			continue
		}
		off := d.txBase + d.txIdx*mmapFrameSize
		hdr := (*tpacket2Hdr)(unsafe.Pointer(&d.ring[off]))
		st := atomic.LoadUint32(&hdr.TpStatus)
		if st != tpStatusAvailable && st != tpStatusWrongFormat {
			// Kick kernel to drain pending TX frames and retry slot once
			_, _, _ = syscall.Syscall6(syscall.SYS_SENDTO, uintptr(d.fd), 0, 0, syscall.MSG_DONTWAIT, 0, 0)
			st = atomic.LoadUint32(&hdr.TpStatus)
			if st != tpStatusAvailable && st != tpStatusWrongFormat {
				break
			}
		}
		copy(d.ring[off+tpacket2HdrLn:off+tpacket2HdrLn+len(f)], f)
		binary.LittleEndian.PutUint32(d.ring[off+4:off+8], uint32(len(f))) // TpLen
		// Release barrier store so payload bytes are visible to kernel before status transitions!
		atomic.StoreUint32(&hdr.TpStatus, tpStatusSendRequest)
		d.txIdx = (d.txIdx + 1) % mmapFrameNr
		queued++
	}

	if queued > 0 {
		for {
			_, _, errno := syscall.Syscall6(syscall.SYS_SENDTO, uintptr(d.fd), 0, 0, syscall.MSG_DONTWAIT, 0, 0)
			if errno == syscall.EINTR {
				continue
			}
			if errno != 0 && errno != syscall.EAGAIN && errno != syscall.ENOBUFS {
				return queued, errno
			}
			break
		}
	}
	return queued, nil
}

func (d *vethMmapDev) Close() error {
	if !d.closed.CompareAndSwap(false, true) {
		return nil
	}
	if d.ring != nil {
		_ = syscall.Munmap(d.ring)
		d.ring = nil
	}
	if d.fd >= 0 {
		_ = syscall.Close(d.fd)
		d.fd = -1
	}
	_, _ = ipCmd("link", "del", "dev", d.hostIf)
	return nil
}

// tapFastDev wraps /dev/tun TAP as an automatic universal fallback when veth/PACKET_MMAP is unavailable.
type tapFastDev struct {
	file    *os.File
	name    string
	pending []byte
	buf     []byte
}

func (t *tapFastDev) Name() string { return t.name }
func (t *tapFastDev) Kind() string { return "tap" }

func (t *tapFastDev) ReadBatch(timeoutMs int, fn func(frame []byte) bool) (int, error) {
	if len(t.pending) > 0 {
		if !fn(t.pending) {
			return 0, nil
		}
		t.pending = nil
		return 1, nil
	}
	rev, err := pollSingleFd(int(t.file.Fd()), pollIn, timeoutMs)
	if err != nil {
		return 0, err
	}
	if rev&pollIn == 0 {
		return 0, nil
	}
	n, err := t.file.Read(t.buf)
	if err != nil || n <= 0 {
		return 0, err
	}
	if !fn(t.buf[:n]) {
		t.pending = append(t.pending[:0], t.buf[:n]...)
		return 0, nil
	}
	return 1, nil
}

func (t *tapFastDev) WriteBatch(frames [][]byte) (int, error) {
	ok := 0
	for _, f := range frames {
		if _, err := t.file.Write(f); err != nil {
			return ok, err
		}
		ok++
	}
	return ok, nil
}

func (t *tapFastDev) Close() error {
	return t.file.Close()
}

// openFastL2Dev prefers zero-copy veth + AF_PACKET PACKET_MMAP, falling back cleanly to /dev/tun TAP.
func openFastL2Dev(requestedName string) (l2FastDev, error) {
	if dev, err := openVethMmapDev(requestedName); err == nil {
		log.Printf("[net-fast] opened zero-copy veth+PACKET_MMAP backend (%s <-> %s, 4MiB shared RX/TX rings)", dev.hostIf, dev.peerIf)
		return dev, nil
	} else {
		log.Printf("[net-fast] veth+PACKET_MMAP unavailable (%v); falling back to /dev/tun TAP", err)
	}
	f, actualName, err := openTapDevice(requestedName)
	if err != nil {
		return nil, err
	}
	return &tapFastDev{
		file: f,
		name: actualName,
		buf:  make([]byte, 2048),
	}, nil
}
