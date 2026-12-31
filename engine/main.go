package main

import (
	"encoding/binary"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// ==================== Linux FunctionFS Constants ====================

const (
	ffsDescriptorsMagicV2 = 3
	ffsStringsMagic       = 2

	ffsHasFSDesc = 1
	ffsHasHSDesc = 2
	ffsHasSSDesc = 4

	ffsEventBind    = 0
	ffsEventUnbind  = 1
	ffsEventEnable  = 2
	ffsEventDisable = 3
	ffsEventSetup   = 4
	ffsEventSuspend = 5
	ffsEventResume  = 6

	usbBulkResetRequest = 0xFF
	usbBulkGetMaxLun    = 0xFE

	storageWakeLockName = "ghostport_storage"
)

// ==================== LUN Spec Parser ====================

type lunFlags []string

func (f *lunFlags) String() string { return strings.Join(*f, ",") }
func (f *lunFlags) Set(v string) error {
	*f = append(*f, v)
	return nil
}

func openLunSpec(spec, ventoyDir string) (*lunUnit, error) {
	// Format: <idx>:<dvd|cdrom|disk|hdd|fat32|dir_fat32|dir_exfat|ventoy>:<ro|rw>:<path>
	parts := strings.SplitN(spec, ":", 4)
	if len(parts) != 4 {
		return nil, fmt.Errorf("invalid --lun spec %q (expected idx:dvd|disk|fat32|dir_fat32|dir_exfat|ventoy:ro|rw:path)", spec)
	}
	idx, err := strconv.Atoi(parts[0])
	if err != nil || idx < 0 || idx > 7 {
		return nil, fmt.Errorf("invalid lun index in %q", spec)
	}
	mode := strings.ToLower(parts[1])
	rwMode := strings.ToLower(parts[2])
	imgPath := parts[3]

	var backend BlockBackend
	switch mode {
	case "dvd", "cdrom":
		backend, err = NewCachedFileBackend(imgPath, 2048, true, true, "DVD-ROM")
	case "disk", "hdd":
		isRo := rwMode != "rw"
		backend, err = NewCachedFileBackend(imgPath, 512, isRo, false, "USB-HDD")
	case "fat32", "vfat32":
		if rwMode == "rw" {
			backend, err = NewWritableVirtualFAT32ISOBackend(imgPath)
		} else {
			backend, err = NewVirtualFAT32Backend(imgPath)
		}
	case "dir_fat32", "folder_fat32":
		if rwMode == "rw" {
			backend, err = NewWritableVirtualFAT32DirBackend(imgPath)
		} else {
			backend, err = NewVirtualFAT32DirBackend(imgPath)
		}
	case "dir_exfat", "folder_exfat", "exfat":
		if rwMode == "rw" {
			backend, err = NewWritableVirtualExFATDirBackend(imgPath)
		} else {
			backend, err = NewVirtualExFATDirBackend(imgPath)
		}
	case "ventoy", "vventoy":
		if rwMode == "rw" {
			backend, err = NewWritableVirtualVentoyBackend(imgPath, ventoyDir)
		} else {
			backend, err = NewVirtualVentoyBackend(imgPath, ventoyDir)
		}
	default:
		return nil, fmt.Errorf("invalid lun mode %q (expected dvd|disk|fat32|dir_fat32|dir_exfat|ventoy)", mode)
	}
	if err != nil {
		return nil, err
	}
	return &lunUnit{
		index:   idx,
		path:    imgPath,
		backend: backend,
	}, nil
}

// ==================== FunctionFS Descriptor Builders ====================

func buildDescriptors() []byte {
	intf := []byte{
		9,    // bLength
		4,    // USB_DT_INTERFACE
		0,    // bInterfaceNumber (strictly Interface 0 in pure boot mode!)
		0,    // bAlternateSetting
		2,    // bNumEndpoints
		0x08, // USB_CLASS_MASS_STORAGE
		0x06, // USB_SC_SCSI
		0x50, // USB_PR_BULK
		1,    // iInterface
	}
	fsIn := []byte{7, 5, 0x81, 0x02, 64, 0, 0}
	fsOut := []byte{7, 5, 0x02, 0x02, 64, 0, 0}

	hsIn := []byte{7, 5, 0x81, 0x02, 0x00, 0x02, 0}
	hsOut := []byte{7, 5, 0x02, 0x02, 0x00, 0x02, 0}

	ssIn := []byte{7, 5, 0x81, 0x02, 0x00, 0x04, 0}
	ssComp := []byte{6, 0x30, 15, 0, 0, 0} // bMaxBurst=15 (16 KiB SuperSpeed bursts)
	ssOut := []byte{7, 5, 0x02, 0x02, 0x00, 0x04, 0}

	var body []byte
	body = append(body, intf...)
	body = append(body, fsIn...)
	body = append(body, fsOut...)
	body = append(body, intf...)
	body = append(body, hsIn...)
	body = append(body, hsOut...)
	body = append(body, intf...)
	body = append(body, ssIn...)
	body = append(body, ssComp...)
	body = append(body, ssOut...)
	body = append(body, ssComp...)

	totalLen := uint32(24 + len(body))
	buf := make([]byte, 24, totalLen)
	binary.LittleEndian.PutUint32(buf[0:4], ffsDescriptorsMagicV2)
	binary.LittleEndian.PutUint32(buf[4:8], totalLen)
	binary.LittleEndian.PutUint32(buf[8:12], ffsHasFSDesc|ffsHasHSDesc|ffsHasSSDesc)
	binary.LittleEndian.PutUint32(buf[12:16], 3)
	binary.LittleEndian.PutUint32(buf[16:20], 3)
	binary.LittleEndian.PutUint32(buf[20:24], 5)
	buf = append(buf, body...)
	return buf
}

func buildStrings() []byte {
	const str = "GhostPort Storage\x00"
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

// ==================== Raw Syscall & Process Hardening Helpers ====================
// Note: rawBulkRead and rawBulkWrite live in sigurg_linux.go (with per-syscall
// rt_sigprocmask SIGURG masking) and sigurg_other.go.

func writeBulkAll(fd int, buf []byte) error {
	return writeBulkAllTracked(fd, buf, nil)
}

func writeBulkAllPinned(fd int, buf []byte) error {
	if len(buf) == 0 {
		_, err := rawBulkWritePinned(fd, nil)
		return err
	}
	off := 0
	for off < len(buf) {
		n, err := rawBulkWritePinned(fd, buf[off:])
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		off += n
	}
	return nil
}

func writeBulkAllTracked(fd int, buf []byte, activeTid *atomic.Int32) error {
	if len(buf) == 0 {
		_, err := rawBulkWriteTracked(fd, nil, activeTid)
		return err
	}
	off := 0
	for off < len(buf) {
		n, err := rawBulkWriteTracked(fd, buf[off:], activeTid)
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		off += n
	}
	return nil
}

func rawRead(fd int, buf []byte) (int, error) {
	var ptr uintptr
	var zero byte
	if len(buf) > 0 {
		ptr = uintptr(unsafe.Pointer(&buf[0]))
	} else {
		ptr = uintptr(unsafe.Pointer(&zero))
	}
	for {
		n, _, errno := syscall.Syscall(syscall.SYS_READ, uintptr(fd), ptr, uintptr(len(buf)))
		if errno == 0 {
			return int(n), nil
		}
		if errno == syscall.EINTR {
			continue
		}
		return -1, errno
	}
}

func rawWrite(fd int, buf []byte) (int, error) {
	var ptr uintptr
	var zero byte
	if len(buf) > 0 {
		ptr = uintptr(unsafe.Pointer(&buf[0]))
	} else {
		ptr = uintptr(unsafe.Pointer(&zero))
	}
	for {
		n, _, errno := syscall.Syscall(syscall.SYS_WRITE, uintptr(fd), ptr, uintptr(len(buf)))
		if errno == 0 {
			return int(n), nil
		}
		if errno == syscall.EINTR {
			continue
		}
		return -1, errno
	}
}

func writeAll(fd int, buf []byte) error {
	if len(buf) == 0 {
		_, err := rawWrite(fd, nil)
		return err
	}
	off := 0
	for off < len(buf) {
		n, err := rawWrite(fd, buf[off:])
		if err != nil {
			return err
		}
		if n <= 0 {
			return io.ErrShortWrite
		}
		off += n
	}
	return nil
}

func haltEndpoint(epFd int, isIn bool) {
	var dummy [1]byte
	if isIn {
		_, _ = rawRead(epFd, dummy[:])
	} else {
		_, _ = rawWrite(epFd, dummy[:])
	}
}

// ==================== EP0 Control Event Loop ====================

func (e *botEngine) runEp0Loop() {
	defer e.wakeLock.SetActive(false, "ep0_exit")
	var evBuf [12]byte
	for !e.stopping.Load() {
		n, err := readEp0Event(e.ep0Fd, evBuf[:], &e.stopping)
		if err != nil {
			if e.stopping.Load() {
				return
			}
			if errors.Is(err, syscall.EAGAIN) {
				continue
			}
			log.Printf("[ep0] read error: %v", err)
			return
		}
		if n < 12 {
			continue
		}
		evType := evBuf[8]
		switch evType {
		case ffsEventBind:
			log.Printf("[ep0] FUNCTIONFS_BIND")
		case ffsEventUnbind:
			log.Printf("[ep0] FUNCTIONFS_UNBIND")
			e.wakeLock.SetActive(false, "FUNCTIONFS_UNBIND")
			e.deactivateAndCloseEndpoints()
			e.syncAllLuns()
		case ffsEventEnable:
			log.Printf("[ep0] FUNCTIONFS_ENABLE")
			e.wakeLock.SetActive(true, "FUNCTIONFS_ENABLE")
			e.resetAllLuns()
			e.setEnabled(true)
		case ffsEventDisable:
			log.Printf("[ep0] FUNCTIONFS_DISABLE")
			e.wakeLock.SetActive(false, "FUNCTIONFS_DISABLE")
			e.deactivateAndCloseEndpoints()
			e.syncAllLuns()
		case ffsEventSuspend:
			if e.verbose {
				log.Printf("[ep0] FUNCTIONFS_SUSPEND")
			}
			e.wakeLock.SetActive(false, "FUNCTIONFS_SUSPEND")
		case ffsEventResume:
			if e.verbose {
				log.Printf("[ep0] FUNCTIONFS_RESUME")
			}
			e.wakeLock.SetActive(true, "FUNCTIONFS_RESUME")
		case ffsEventSetup:
			reqType := evBuf[0]
			req := evBuf[1]
			wValue := binary.LittleEndian.Uint16(evBuf[2:4])
			wIndex := binary.LittleEndian.Uint16(evBuf[4:6])
			wLength := binary.LittleEndian.Uint16(evBuf[6:8])
			e.handleSetup(reqType, req, wValue, wIndex, wLength)
		}
	}
}

func (e *botEngine) handleSetup(reqType, req byte, wValue, wIndex, wLength uint16) {
	// Class | Interface | IN -> GET_MAX_LUN (0xFE)
	if reqType == 0xA1 && req == usbBulkGetMaxLun && wValue == 0 && wLength >= 1 {
		if e.verbose {
			log.Printf("[ep0] GET_MAX_LUN (iface=%d) -> %d", wIndex, e.maxLun)
		}
		_, _ = ep0SetupWrite(e.ep0Fd, []byte{e.maxLun})
		return
	}
	// Class | Interface | OUT -> BULK_ONLY_MASS_STORAGE_RESET (0xFF)
	if reqType == 0x21 && req == usbBulkResetRequest && wValue == 0 && wLength == 0 {
		log.Printf("[ep0] BULK_ONLY_MASS_STORAGE_RESET (iface=%d)", wIndex)
		e.resetAllLuns()
		_, _ = ep0SetupRead(e.ep0Fd, nil)
		return
	}

	log.Printf("[ep0] stalling unknown setup reqType=0x%02x req=0x%02x val=0x%04x idx=0x%04x len=%d",
		reqType, req, wValue, wIndex, wLength)
	var dummy [1]byte
	if (reqType & 0x80) != 0 {
		_, _ = ep0SetupRead(e.ep0Fd, dummy[:])
	} else {
		_, _ = ep0SetupWrite(e.ep0Fd, dummy[:])
	}
}

// ==================== Main ====================

func main() {
	ffsDir := flag.String("ffs", "/dev/usb-ffs/ghostport", "FunctionFS mountpoint directory")
	readyFile := flag.String("ready-file", "", "Optional path written with READY once FunctionFS descriptors are registered")
	inspectISO := flag.String("inspect-iso", "", "Inspect an ISO image for Zero-Copy FAT32 compatibility and exit")
	ventoyDir := flag.String("ventoy-dir", "/data/adb/ghostport/ventoy", "Directory holding Ventoy boot.img, core.img, and ventoy.disk.img")
	installVentoy := flag.String("install-ventoy", "", "Install official Ventoy payload into --ventoy-dir from 'auto' (GitHub) or local .tar.gz/.zip and exit")
	hidMode := flag.String("hid-mode", "", "Precision HID mode: ptp (Windows Precision Touchpad) or apple (Apple Magic Trackpad 2)")
	netMode := flag.String("net-mode", "", "Self-owned USB network mode: kernel (f_ncm/f_rndis), ffs-rndis, or ffs-ncm")
	netProto := flag.String("net-proto", "", "Network protocol label (rndis or ncm)")
	netFuncDir := flag.String("net-func-dir", "", "Optional ConfigFS function dir to dynamically resolve kernel ifname after UDC bind")
	netIface := flag.String("net-iface", "usb0", "USB network interface name")
	netGateway := flag.String("net-gateway", defaultNetGateway, "Phone-side static IPv4 gateway")
	netClient := flag.String("net-client", defaultNetClient, "PC-side DHCP IPv4 address")
	netPrefix := flag.Int("net-prefix", defaultNetPrefixLen, "IPv4 CIDR prefix length")
	netDNS := flag.String("net-dns", defaultNetDNSServers, "Comma-separated DNS servers offered via DHCP")
	netFollowVPN := flag.Bool("net-follow-vpn", true, "Route PC traffic automatically through active phone VPN (tun0/wg0/tailscale0)")
	netStatusFile := flag.String("net-status-file", "", "Optional JSON file updated with live USB network/VPN status")
	netControlFile := flag.String("net-control-file", "", "Optional JSON control file polled/reloaded on SIGUSR1 (e.g. {\"follow_vpn\":false})")
	streamPort := flag.Int("stream-port", 22293, "Loopback TCP port for 36-byte binary HID frames")
	tokenFile := flag.String("token-file", "", "Path to RPC authentication token file for HID stream server")
	verbose := flag.Bool("v", false, "Verbose SCSI/EP0/HID logging")
	var lunsRaw lunFlags
	flag.Var(&lunsRaw, "lun", "LUN spec <idx>:<dvd|disk|fat32|dir_fat32|dir_exfat|ventoy>:<ro|rw>:<path> (repeatable)")
	flag.Parse()

	log.SetFlags(log.LstdFlags | log.Lmicroseconds)

	if *installVentoy != "" {
		ver, err := InstallVentoyPayload(*installVentoy, *ventoyDir)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERR: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("OK version=%s dir=%s\n", ver, *ventoyDir)
		os.Exit(0)
	}

	if *inspectISO != "" {
		v, err := NewVirtualFAT32Backend(*inspectISO)
		if err != nil {
			fmt.Fprintf(os.Stderr, "ERR: %v\n", err)
			os.Exit(1)
		}
		defer v.Close()
		fmt.Printf("OK format=%s label=%q files=%d dirs=%d max_file=%d vfat_bytes=%d\n",
			v.tree.Format, strings.TrimSpace(string(v.volLabel[:])),
			v.tree.FileCount, v.tree.DirCount, v.tree.MaxFileSize, v.TotalBytes())
		os.Exit(0)
	}

	if *hidMode != "" {
		runHidMode(*hidMode, *ffsDir, *readyFile, *streamPort, *tokenFile, *verbose)
		return
	}

	if *netMode != "" {
		ncfg, err := parseNetConfig(*netMode, *netProto, *ffsDir, *netFuncDir, *netIface, *netGateway, *netClient,
			*netPrefix, *netDNS, *netFollowVPN, *readyFile, *netStatusFile, *netControlFile, *verbose)
		if err != nil {
			log.Fatalf("net config error: %v", err)
		}
		runNetMode(ncfg)
		return
	}

	if len(lunsRaw) == 0 {
		log.Fatalf("at least one --lun is required (or specify --hid-mode / --net-mode)")
	}

	hardenProcess()
	storageWL := newUSBWakeLock(storageWakeLockName)
	defer storageWL.Close()

	maxIdx := 0
	parsed := make(map[int]*lunUnit)
	for _, sp := range lunsRaw {
		u, err := openLunSpec(sp, *ventoyDir)
		if err != nil {
			log.Fatalf("lun error: %v", err)
		}
		parsed[u.index] = u
		if u.index > maxIdx {
			maxIdx = u.index
		}
	}
	lunSlice := make([]*lunUnit, maxIdx+1)
	for idx, u := range parsed {
		lunSlice[idx] = u
		log.Printf("LUN %d ready: mode=%s ro=%v blocks=%d blockSize=%d bytes=%d path=%s",
			idx, u.backend.ModeName(), u.isRO(), u.numBlks(), u.blkSize(), u.backend.TotalBytes(), u.path)
	}
	defer func() {
		for _, u := range lunSlice {
			if u != nil && u.backend != nil {
				_ = u.backend.Close()
			}
		}
	}()

	ep0Path := filepath.Join(*ffsDir, "ep0")
	ep0Fd, err := syscall.Open(ep0Path, syscall.O_RDWR, 0)
	if err != nil {
		log.Fatalf("open %s: %v", ep0Path, err)
	}
	defer syscall.Close(ep0Fd)

	descs := buildDescriptors()
	if err := writeAll(ep0Fd, descs); err != nil {
		log.Fatalf("write descriptors to ep0 (%d bytes): %v", len(descs), err)
	}
	strs := buildStrings()
	if err := writeAll(ep0Fd, strs); err != nil {
		log.Fatalf("write strings to ep0 (%d bytes): %v", len(strs), err)
	}
	if err := setEp0NonBlock(ep0Fd); err != nil {
		log.Fatalf("set O_NONBLOCK on %s: %v", ep0Path, err)
	}

	// Do NOT open ep1/ep2 before FUNCTIONFS_ENABLE! Holding ep1/ep2 open across FUNCTIONFS_UNBIND
	// deadlocks Linux f_fs.c functionfs_unbind() (gi->lock) when sharing a composite gadget with adbd.
	usr1Ch := make(chan os.Signal, 4)
	signal.Notify(usr1Ch, syscall.SIGUSR1)
	go func() {
		for range usr1Ch {
		}
	}()

	log.Printf("GhostPort v1.2.1 Go Storage Engine ready (maxLun=%d, dynamic ep1/ep2, 8MiB read-ahead, OptiPlex-390 hardened)", maxIdx)
	if *readyFile != "" {
		_ = os.WriteFile(*readyFile, []byte("READY\n"), 0600)
	}

	eng := &botEngine{
		ep0Fd:    ep0Fd,
		ffsDir:   *ffsDir,
		luns:     lunSlice,
		maxLun:   byte(maxIdx),
		verbose:  *verbose,
		wakeLock: storageWL,
		ioBuf:    make([]byte, ioChunkBytes),
	}
	eng.stateCond = sync.NewCond(&eng.stateMu)

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, syscall.SIGTERM, syscall.SIGINT)

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		eng.runEp0Loop()
	}()
	go func() {
		defer wg.Done()
		eng.runBulkLoop()
	}()

	sig := <-sigCh
	log.Printf("Received signal %v; flushing & shutting down GhostPort storage engine...", sig)
	eng.stopping.Store(true)
	eng.deactivateAndCloseEndpoints()
	for _, u := range lunSlice {
		if u != nil && u.backend != nil {
			_ = u.backend.Close()
		}
	}
	if *readyFile != "" {
		_ = os.Remove(*readyFile)
	}
	_ = syscall.Close(ep0Fd)
	storageWL.Close()
	os.Exit(0)
}
