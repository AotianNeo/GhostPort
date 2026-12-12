package main

// l2FastDev abstracts a high-throughput L2 Ethernet backend bridging Linux kernel
// networking with FunctionFS USB networking (RNDIS / NCM).
// Preferred Linux backend: veth pair + AF_PACKET PACKET_MMAP (TPACKET_V2) shared
// RX/TX rings (zero per-frame read/write syscalls & zero intermediate copies).
// Automatic fallback: /dev/tun TAP device.
type l2FastDev interface {
	Name() string
	Kind() string
	// ReadBatch waits up to timeoutMs for >=1 Ethernet frame from the kernel stack and
	// invokes fn(frame) with a slice valid for the duration of the callback.
	// If fn returns false, that frame is NOT consumed and remains pending for the next call.
	ReadBatch(timeoutMs int, fn func(frame []byte) bool) (int, error)
	// WriteBatch injects one or more Ethernet frames into the kernel stack in a single flush.
	WriteBatch(frames [][]byte) (int, error)
	Close() error
}
