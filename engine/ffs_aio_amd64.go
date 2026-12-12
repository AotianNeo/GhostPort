//go:build linux && amd64

package main

// Linux x86_64 AIO syscall numbers.
const (
	sysIoSetup     uintptr = 206
	sysIoDestroy   uintptr = 207
	sysIoGetevents uintptr = 208
	sysIoSubmit    uintptr = 209
	sysIoCancel    uintptr = 210
)
