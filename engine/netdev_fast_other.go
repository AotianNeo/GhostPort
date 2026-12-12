//go:build !linux

package main

import "fmt"

func openFastL2Dev(requestedName string) (l2FastDev, error) {
	return nil, fmt.Errorf("fast L2 netdev is only supported on Linux")
}
