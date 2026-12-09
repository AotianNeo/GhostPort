//go:build linux

package main

import (
	"runtime"
	"sync/atomic"
	"syscall"
	"unsafe"
)

// Linux rt_sigprocmask constants (identical on arm64/amd64/arm/386).
const (
	linuxSigBlock   = 0
	linuxSigUnblock = 1
	linuxSigSetSize = 8
	sigurgMask      = uint64(1) << (uint(syscall.SIGURG) - 1)
)

// kickThread sends SIGUSR1 to a specific Linux thread ID so a blocking FunctionFS
// ep1/ep2 read or write returns EINTR immediately on FUNCTIONFS_DISABLE/UNBIND.
func kickThread(tid int) {
	if tid > 0 {
		_ = syscall.Tgkill(syscall.Getpid(), tid, syscall.SIGUSR1)
	}
}

// rawBulkRead performs a non-retrying FunctionFS Bulk-OUT read while masking SIGURG
// on the current OS thread for the exact duration of the blocking syscall.
// This guarantees immunity to Go async-preemption EINTR even when ghostport-engine
// is launched standalone from CLI without GODEBUG=asyncpreemptoff=1, while leaving
// SIGURG unblocked between syscalls so Go GC STW preemption is completely unaffected.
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

	runtime.LockOSThread()
	if activeTid != nil {
		activeTid.Store(int32(syscall.Gettid()))
	}
	mask := sigurgMask
	_, _, _ = syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK,
		linuxSigBlock, uintptr(unsafe.Pointer(&mask)), 0, linuxSigSetSize, 0, 0)
	n, _, errno := syscall.Syscall(syscall.SYS_READ, uintptr(fd), ptr, uintptr(len(buf)))
	_, _, _ = syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK,
		linuxSigUnblock, uintptr(unsafe.Pointer(&mask)), 0, linuxSigSetSize, 0, 0)
	if activeTid != nil {
		activeTid.Store(0)
	}
	runtime.UnlockOSThread()

	if errno == 0 {
		return int(n), nil
	}
	return -1, errno
}

// rawBulkWrite performs a non-retrying FunctionFS Bulk-IN / Interrupt-IN write while
// masking SIGURG on the current OS thread for the exact duration of the syscall.
// Kernel ffs_epfile_io dequeues an in-flight USB request on signal interruption, so
// preventing SIGURG delivery during the syscall eliminates host stream corruption.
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

	runtime.LockOSThread()
	if activeTid != nil {
		activeTid.Store(int32(syscall.Gettid()))
	}
	mask := sigurgMask
	_, _, _ = syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK,
		linuxSigBlock, uintptr(unsafe.Pointer(&mask)), 0, linuxSigSetSize, 0, 0)
	n, _, errno := syscall.Syscall(syscall.SYS_WRITE, uintptr(fd), ptr, uintptr(len(buf)))
	_, _, _ = syscall.RawSyscall6(syscall.SYS_RT_SIGPROCMASK,
		linuxSigUnblock, uintptr(unsafe.Pointer(&mask)), 0, linuxSigSetSize, 0, 0)
	if activeTid != nil {
		activeTid.Store(0)
	}
	runtime.UnlockOSThread()

	if errno == 0 {
		return int(n), nil
	}
	return -1, errno
}
