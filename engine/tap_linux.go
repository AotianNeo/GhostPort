//go:build linux

package main

import (
	"fmt"
	"os"
	"strings"
	"syscall"
	"unsafe"
)

const (
	tunSetIffIoctl = 0x400454ca
	iffTap         = 0x0002
	iffNoPi        = 0x1000
)

type ifReq struct {
	Name  [16]byte
	Flags uint16
	Pad   [22]byte
}

// openTapDevice creates a Linux L2 Ethernet TAP device via /dev/tun (Android)
// or /dev/net/tun (standard Linux) with IFF_TAP|IFF_NO_PI.
func openTapDevice(requestedName string) (*os.File, string, error) {
	var fd int
	var err error
	for _, devPath := range []string{"/dev/tun", "/dev/net/tun"} {
		fd, err = syscall.Open(devPath, syscall.O_RDWR|syscall.O_CLOEXEC, 0)
		if err == nil {
			break
		}
	}
	if err != nil {
		return nil, "", fmt.Errorf("open /dev/tun or /dev/net/tun: %w", err)
	}

	tryIoctl := func(name string) (string, syscall.Errno) {
		var req ifReq
		req.Flags = iffTap | iffNoPi
		if name != "" {
			copy(req.Name[:15], name)
		}
		_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, uintptr(fd), uintptr(tunSetIffIoctl), uintptr(unsafe.Pointer(&req)))
		if errno != 0 {
			return "", errno
		}
		return strings.TrimRight(string(req.Name[:]), "\x00"), 0
	}

	actualName, errno := tryIoctl(requestedName)
	if errno != 0 && requestedName != "" && (errno == syscall.EINVAL || errno == syscall.EBUSY || errno == syscall.EEXIST) {
		// Fallback when requestedName is already held by a non-TAP kernel netdev (e.g. f_ncm usb0).
		actualName, errno = tryIoctl("gpnet%d")
	}
	if errno != 0 {
		_ = syscall.Close(fd)
		return nil, "", fmt.Errorf("ioctl TUNSETIFF(%q): %w", requestedName, errno)
	}

	return os.NewFile(uintptr(fd), actualName), actualName, nil
}

// bindSocketToDevice binds a UDP socket strictly to one network interface so
// our built-in DHCPv4 server never collides with Wi-Fi hotspot or other NICs.
func bindSocketToDevice(fd int, iface string) error {
	if iface == "" {
		return nil
	}
	return syscall.SetsockoptString(fd, syscall.SOL_SOCKET, syscall.SO_BINDTODEVICE, iface)
}
