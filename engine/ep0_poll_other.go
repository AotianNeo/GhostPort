//go:build !linux

package main

import (
	"sync/atomic"
	"syscall"
)

func setEp0NonBlock(fd int) error {
	return nil
}

func readEp0Event(fd int, buf []byte, stopping *atomic.Bool) (int, error) {
	if stopping.Load() {
		return 0, syscall.ECANCELED
	}
	return rawRead(fd, buf)
}

func ep0SetupRead(fd int, buf []byte) (int, error) {
	return rawRead(fd, buf)
}

func ep0SetupWrite(fd int, buf []byte) (int, error) {
	return rawWrite(fd, buf)
}
