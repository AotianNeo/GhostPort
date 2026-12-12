//go:build !linux

package main

import (
	"errors"
	"os"
)

func openTapDevice(requestedName string) (*os.File, string, error) {
	return nil, "", errors.New("TAP device is only supported on Linux")
}

func bindSocketToDevice(fd int, iface string) error {
	return nil
}
