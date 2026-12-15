//go:build !linux

package main

import (
	"sync/atomic"
	"syscall"
	"unsafe"
)

func kickThread(tid int) {}

func pinBulkThread(activeTid *atomic.Int32) func() {
	return func() {}
}

func rawBulkReadPinned(fd int, buf []byte) (int, error) {
	return rawBulkReadTracked(fd, buf, nil)
}

func rawBulkWritePinned(fd int, buf []byte) (int, error) {
	return rawBulkWriteTracked(fd, buf, nil)
}

func rawBulkRead(fd int, buf []byte) (int, error) {
	return rawBulkReadTracked(fd, buf, nil)
}

func rawBulkReadTracked(fd int, buf []byte, activeTid *atomic.Int32) (int, error) {
	var ptr uintptr
	var zero byte
	if len(buf) > 0 {
		ptr = uintptr(unsafe.Pointer(&buf[0]))
	} else {
		ptr = uintptr(unsafe.Pointer(&zero))
	}
	n, _, errno := syscall.Syscall(syscall.SYS_READ, uintptr(fd), ptr, uintptr(len(buf)))
	if errno == 0 {
		return int(n), nil
	}
	return -1, errno
}

func rawBulkWrite(fd int, buf []byte) (int, error) {
	return rawBulkWriteTracked(fd, buf, nil)
}

func rawBulkWriteTracked(fd int, buf []byte, activeTid *atomic.Int32) (int, error) {
	var ptr uintptr
	var zero byte
	if len(buf) > 0 {
		ptr = uintptr(unsafe.Pointer(&buf[0]))
	} else {
		ptr = uintptr(unsafe.Pointer(&zero))
	}
	n, _, errno := syscall.Syscall(syscall.SYS_WRITE, uintptr(fd), ptr, uintptr(len(buf)))
	if errno == 0 {
		return int(n), nil
	}
	return -1, errno
}
