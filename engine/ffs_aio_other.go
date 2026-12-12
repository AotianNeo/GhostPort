//go:build !linux

package main

import (
	"fmt"
	"time"
)

type linuxIOEvent struct {
	Data uint64
	Obj  uint64
	Res  int64
	Res2 int64
}

type ffsAioRing struct{}

func newFfsAioRing(epFd int, isWrite bool, depth, slotSize int) (*ffsAioRing, error) {
	return nil, fmt.Errorf("linux AIO unavailable on non-Linux platform")
}
func (r *ffsAioRing) Close()                                             {}
func (r *ffsAioRing) FreeCount() int                                     { return 0 }
func (r *ffsAioRing) Inflight() int                                      { return 0 }
func (r *ffsAioRing) PopFreeSlot() (int, []byte, bool)                   { return -1, nil, false }
func (r *ffsAioRing) PushFreeSlot(idx int)                               {}
func (r *ffsAioRing) SlotBuf(idx int) []byte                             { return nil }
func (r *ffsAioRing) SubmitBatch(indices []int, lengths []int) (int, error) { return 0, nil }
func (r *ffsAioRing) Reap(minNr int, timeout time.Duration) ([]linuxIOEvent, error) {
	return nil, nil
}
