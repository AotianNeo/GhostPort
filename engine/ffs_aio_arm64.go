//go:build linux && arm64

package main

// Linux arm64 generic asm-generic/unistd.h AIO syscall numbers.
const (
	sysIoSetup     uintptr = 0
	sysIoDestroy   uintptr = 1
	sysIoSubmit    uintptr = 2
	sysIoCancel    uintptr = 3
	sysIoGetevents uintptr = 4
)
