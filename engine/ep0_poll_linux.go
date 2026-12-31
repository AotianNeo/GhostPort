//go:build linux

package main

import (
	"errors"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"
)

const (
	ep0PollIn   int16 = 0x0001
	ep0PollOut  int16 = 0x0004
	ep0PollErr  int16 = 0x0008
	ep0PollHup  int16 = 0x0010
	ep0PollNval int16 = 0x0020
)

type linuxPollFd struct {
	Fd      int32
	Events  int16
	Revents int16
}

// setEp0NonBlock enables O_NONBLOCK on FunctionFS ep0 after descriptors and
// strings are registered. On Linux 6.12 drivers/usb/gadget/function/f_fs.c,
// blocking ffs_ep0_read() sleeps while holding ffs->mutex, deadlocking
// functionfs_unbind() (and ConfigFS gi->lock) whenever an external manager
// such as AltDusB writes "" to g1/UDC. Waiting via ppoll(POLLIN) plus
// non-blocking read never sleeps holding ffs->mutex.
func setEp0NonBlock(fd int) error {
	return syscall.SetNonblock(fd, true)
}

func pollFdTimeout(fd int, events int16, timeout time.Duration) (int16, error) {
	pfd := linuxPollFd{Fd: int32(fd), Events: events}
	ts := syscall.NsecToTimespec(timeout.Nanoseconds())
	n, _, errno := syscall.Syscall6(
		syscall.SYS_PPOLL,
		uintptr(unsafe.Pointer(&pfd)),
		1,
		uintptr(unsafe.Pointer(&ts)),
		0, // sigmask = NULL
		0, // sigsetsize = 0
		0,
	)
	if errno != 0 {
		return 0, errno
	}
	if n == 0 {
		return 0, nil
	}
	return pfd.Revents, nil
}

// readEp0Event waits via ppoll(POLLIN) without holding ffs->mutex and reads one
// FunctionFS event packet with non-blocking read(2).
func readEp0Event(fd int, buf []byte, stopping *atomic.Bool) (int, error) {
	for !stopping.Load() {
		revents, err := pollFdTimeout(fd, ep0PollIn, 200*time.Millisecond)
		if err != nil {
			if errors.Is(err, syscall.EINTR) {
				continue
			}
			return -1, err
		}
		if revents == 0 {
			continue
		}
		if (revents & ep0PollNval) != 0 {
			return -1, syscall.EBADF
		}
		if (revents & (ep0PollIn | ep0PollErr | ep0PollHup)) != 0 {
			n, rerr := rawRead(fd, buf)
			if rerr != nil {
				if errors.Is(rerr, syscall.EAGAIN) || errors.Is(rerr, syscall.EWOULDBLOCK) {
					// Yield briefly if kernel ffs->mutex is transiently held by functionfs_unbind()
					time.Sleep(2 * time.Millisecond)
					continue
				}
				return -1, rerr
			}
			return n, nil
		}
	}
	return 0, syscall.ECANCELED
}

// ep0SetupRead completes an EP0 Control-OUT data/status stage on a non-blocking ep0 fd.
func ep0SetupRead(fd int, buf []byte) (int, error) {
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		n, err := rawRead(fd, buf)
		if err == nil || (!errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EWOULDBLOCK)) {
			return n, err
		}
		if time.Now().After(deadline) {
			return -1, err
		}
		time.Sleep(1 * time.Millisecond)
	}
}

// ep0SetupWrite completes an EP0 Control-IN data/status stage on a non-blocking ep0 fd.
func ep0SetupWrite(fd int, buf []byte) (int, error) {
	deadline := time.Now().Add(500 * time.Millisecond)
	for {
		n, err := rawWrite(fd, buf)
		if err == nil || (!errors.Is(err, syscall.EAGAIN) && !errors.Is(err, syscall.EWOULDBLOCK)) {
			return n, err
		}
		if time.Now().After(deadline) {
			return -1, err
		}
		time.Sleep(1 * time.Millisecond)
	}
}
