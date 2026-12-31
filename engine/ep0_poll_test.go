//go:build linux

package main

import (
	"errors"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestReadEp0EventPollAndCleanStop(t *testing.T) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		t.Fatalf("pipe: %v", err)
	}
	defer syscall.Close(fds[0])
	defer syscall.Close(fds[1])

	if err := setEp0NonBlock(fds[0]); err != nil {
		t.Fatalf("setEp0NonBlock: %v", err)
	}

	var stopping atomic.Bool
	evOut := make(chan [12]byte, 1)
	errOut := make(chan error, 1)

	go func() {
		var buf [12]byte
		n, err := readEp0Event(fds[0], buf[:], &stopping)
		if err != nil {
			errOut <- err
			return
		}
		if n != 12 {
			errOut <- errors.New("short read")
			return
		}
		evOut <- buf
	}()

	// Write one 12-byte FunctionFS event (FUNCTIONFS_UNBIND = 1 at offset 8)
	var sample [12]byte
	sample[8] = ffsEventUnbind
	if _, err := syscall.Write(fds[1], sample[:]); err != nil {
		t.Fatalf("write: %v", err)
	}

	select {
	case got := <-evOut:
		if got[8] != ffsEventUnbind {
			t.Fatalf("expected event %d, got %d", ffsEventUnbind, got[8])
		}
	case err := <-errOut:
		t.Fatalf("unexpected error: %v", err)
	case <-time.After(time.Second):
		t.Fatalf("timed out waiting for readEp0Event")
	}

	// Verify stopping terminates poll cleanly within timeout without hanging on read(2)
	done := make(chan error, 1)
	go func() {
		var buf [12]byte
		_, err := readEp0Event(fds[0], buf[:], &stopping)
		done <- err
	}()
	time.Sleep(30 * time.Millisecond)
	stopping.Store(true)
	select {
	case err := <-done:
		if !errors.Is(err, syscall.ECANCELED) {
			t.Fatalf("expected ECANCELED on stop, got %v", err)
		}
	case <-time.After(time.Second):
		t.Fatalf("readEp0Event did not exit after stopping=true")
	}
}
