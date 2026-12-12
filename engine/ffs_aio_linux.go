//go:build linux

package main

import (
	"fmt"
	"syscall"
	"time"
	"unsafe"
)

// Linux kernel AIO ABI (uapi/linux/aio_abi.h) — identical layout on arm64 & amd64.
const (
	aioCmdPread  uint16 = 0
	aioCmdPwrite uint16 = 1

	// Syscall numbers on linux/arm64 (and overridden cleanly via arch constants below if needed).
	// GhostPort engine runs on Android arm64; keep explicit guards via runtime/build if ever cross-compiled.
)

type linuxIOCB struct {
	Data      uint64
	Key       uint32
	RwFlags   int32
	LioOpcode uint16
	ReqPrio   int16
	Fildes    uint32
	Buf       uint64
	Nbytes    uint64
	Offset    int64
	Reserved2 uint64
	Flags     uint32
	Resfd     uint32
}

type linuxIOEvent struct {
	Data uint64
	Obj  uint64
	Res  int64
	Res2 int64
}

type linuxTimespec struct {
	Sec  int64
	Nsec int64
}

// ffsAioRing manages a pool of fixed page-aligned buffers submitted concurrently
// to a FunctionFS bulk endpoint via Linux AIO (io_setup / io_submit / io_getevents).
// This keeps multiple USB Bulk URBs queued in the DWC3 DMA engine simultaneously
// (eliminating inter-transfer USB bus bubbles) with zero per-transfer heap allocations.
type ffsAioRing struct {
	ctx      uintptr
	epFd     int
	opcode   uint16
	depth    int
	slotSize int

	backing []byte
	slots   [][]byte
	iocbs   []linuxIOCB
	ptrs    []*linuxIOCB
	events  []linuxIOEvent
	freeIdx []int
	inflight int
}

func newFfsAioRing(epFd int, isWrite bool, depth, slotSize int) (*ffsAioRing, error) {
	if depth < 2 {
		depth = 2
	}
	if slotSize < 4096 {
		slotSize = 4096
	}
	// Align each slot to 4096 bytes for optimal DMA mapping inside f_fs / dwc3.
	alignedSlot := (slotSize + 4095) &^ 4095

	var ctx uintptr
	_, _, errno := syscall.RawSyscall(sysIoSetup, uintptr(depth), uintptr(unsafe.Pointer(&ctx)), 0)
	if errno != 0 {
		return nil, fmt.Errorf("io_setup(%d): %w", depth, errno)
	}

	// Allocate single page-aligned anonymous mmap region so buffers are never moved by GC
	// and stay safely pinned for kernel AIO DMA completion.
	totalBytes := depth * alignedSlot
	backing, err := syscall.Mmap(-1, 0, totalBytes, syscall.PROT_READ|syscall.PROT_WRITE, syscall.MAP_PRIVATE|syscall.MAP_ANONYMOUS)
	if err != nil {
		_, _, _ = syscall.RawSyscall(sysIoDestroy, ctx, 0, 0)
		return nil, fmt.Errorf("mmap aio backing (%dB): %w", totalBytes, err)
	}

	opcode := aioCmdPread
	if isWrite {
		opcode = aioCmdPwrite
	}

	r := &ffsAioRing{
		ctx:      ctx,
		epFd:     epFd,
		opcode:   opcode,
		depth:    depth,
		slotSize: alignedSlot,
		backing:  backing,
		slots:    make([][]byte, depth),
		iocbs:    make([]linuxIOCB, depth),
		ptrs:     make([]*linuxIOCB, depth),
		events:   make([]linuxIOEvent, depth),
		freeIdx:  make([]int, 0, depth),
	}
	for i := 0; i < depth; i++ {
		r.slots[i] = backing[i*alignedSlot : (i+1)*alignedSlot]
		r.freeIdx = append(r.freeIdx, i)
	}
	return r, nil
}

func (r *ffsAioRing) Close() {
	if r == nil {
		return
	}
	if r.ctx != 0 {
		_, _, _ = syscall.Syscall(sysIoDestroy, r.ctx, 0, 0)
		r.ctx = 0
	}
	if r.backing != nil {
		_ = syscall.Munmap(r.backing)
		r.backing = nil
	}
}

func (r *ffsAioRing) FreeCount() int {
	return len(r.freeIdx)
}

func (r *ffsAioRing) Inflight() int {
	return r.inflight
}

func (r *ffsAioRing) PopFreeSlot() (int, []byte, bool) {
	n := len(r.freeIdx)
	if n == 0 {
		return -1, nil, false
	}
	idx := r.freeIdx[n-1]
	r.freeIdx = r.freeIdx[:n-1]
	return idx, r.slots[idx], true
}

func (r *ffsAioRing) PushFreeSlot(idx int) {
	if idx >= 0 && idx < r.depth {
		r.freeIdx = append(r.freeIdx, idx)
	}
}

func (r *ffsAioRing) SlotBuf(idx int) []byte {
	return r.slots[idx]
}

// SubmitBatch queues one or more slots onto the FunctionFS endpoint in a single io_submit syscall.
func (r *ffsAioRing) SubmitBatch(indices []int, lengths []int) (int, error) {
	if len(indices) == 0 {
		return 0, nil
	}
	for i, idx := range indices {
		n := lengths[i]
		if n <= 0 || n > r.slotSize {
			n = r.slotSize
		}
		cb := &r.iocbs[idx]
		*cb = linuxIOCB{
			Data:      uint64(idx),
			LioOpcode: r.opcode,
			Fildes:    uint32(r.epFd),
			Buf:       uint64(uintptr(unsafe.Pointer(&r.slots[idx][0]))),
			Nbytes:    uint64(n),
			Offset:    0,
		}
		r.ptrs[i] = cb
	}
	for {
		ret, _, errno := syscall.Syscall(
			sysIoSubmit,
			r.ctx,
			uintptr(len(indices)),
			uintptr(unsafe.Pointer(&r.ptrs[0])),
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return 0, errno
		}
		submitted := int(ret)
		r.inflight += submitted
		return submitted, nil
	}
}

// Reap retrieves completed AIO events. minNr=0 with timeout=0 performs a non-blocking reap.
func (r *ffsAioRing) Reap(minNr int, timeout time.Duration) ([]linuxIOEvent, error) {
	var ts linuxTimespec
	var tsPtr uintptr
	if timeout >= 0 {
		ts.Sec = int64(timeout / time.Second)
		ts.Nsec = int64(timeout % time.Second)
		tsPtr = uintptr(unsafe.Pointer(&ts))
	}
	for {
		ret, _, errno := syscall.Syscall6(
			sysIoGetevents,
			r.ctx,
			uintptr(minNr),
			uintptr(len(r.events)),
			uintptr(unsafe.Pointer(&r.events[0])),
			tsPtr,
			0,
		)
		if errno == syscall.EINTR {
			continue
		}
		if errno != 0 {
			return nil, errno
		}
		n := int(ret)
		r.inflight -= n
		if r.inflight < 0 {
			r.inflight = 0
		}
		return r.events[:n], nil
	}
}
