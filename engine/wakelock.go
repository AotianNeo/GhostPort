package main

import (
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

const (
	defaultWakeLockPath        = "/sys/power/wake_lock"
	defaultWakeUnlockPath      = "/sys/power/wake_unlock"
	defaultUDCRootPath         = "/sys/class/udc"
	defaultAndroidUSBStatePath = "/sys/class/android_usb/android0/state"
	defaultNetClassRootPath    = "/sys/class/net"
)

// hardenProcess marks the engine immune from Android's Low Memory Killer without
// acquiring a kernel wakelock. Wakelocks are strictly gated on active USB host
// attachment via usbWakeLock so the phone can enter deep sleep whenever USB is
// unplugged or connected only to a wall charger.
func hardenProcess() {
	_ = os.WriteFile("/proc/self/oom_score_adj", []byte("-1000\n"), 0644)
}

func releaseWakeLock(lockName string) {
	if lockName == "" {
		return
	}
	_ = os.WriteFile(defaultWakeUnlockPath, []byte(lockName+"\n"), 0644)
}

// usbWakeLock manages a Linux kernel userspace wakelock (/sys/power/wake_lock)
// that is acquired only while a USB host is actively configured/resumed and
// released immediately on USB disconnect, suspend, unbind, or shutdown.
type usbWakeLock struct {
	name       string
	lockPath   string
	unlockPath string

	mu     sync.Mutex
	held   bool
	closed bool
}

func newUSBWakeLock(name string) *usbWakeLock {
	return newUSBWakeLockAt(name, defaultWakeLockPath, defaultWakeUnlockPath)
}

func newUSBWakeLockAt(name, lockPath, unlockPath string) *usbWakeLock {
	wl := &usbWakeLock{
		name:       strings.TrimSpace(name),
		lockPath:   lockPath,
		unlockPath: unlockPath,
	}
	// Clear any stale lock left behind if a prior engine process was SIGKILLed while active.
	if wl.name != "" && wl.unlockPath != "" {
		_ = os.WriteFile(wl.unlockPath, []byte(wl.name+"\n"), 0644)
	}
	return wl
}

// SetActive transitions the wakelock state only when needed, avoiding redundant sysfs writes.
func (w *usbWakeLock) SetActive(active bool, reason string) {
	if w == nil || w.name == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	if w.closed {
		if w.held {
			_ = os.WriteFile(w.unlockPath, []byte(w.name+"\n"), 0644)
			w.held = false
		}
		return
	}
	if active == w.held {
		return
	}
	if active {
		if err := os.WriteFile(w.lockPath, []byte(w.name+"\n"), 0644); err == nil {
			w.held = true
			log.Printf("[wakelock] acquired %s (%s)", w.name, reason)
		}
	} else {
		_ = os.WriteFile(w.unlockPath, []byte(w.name+"\n"), 0644)
		w.held = false
		log.Printf("[wakelock] released %s (%s)", w.name, reason)
	}
}

func (w *usbWakeLock) IsHeld() bool {
	if w == nil {
		return false
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.held
}

// Close permanently prevents future acquisitions and unconditionally releases the wakelock.
func (w *usbWakeLock) Close() {
	if w == nil || w.name == "" {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()

	wasHeld := w.held
	w.closed = true
	w.held = false
	_ = os.WriteFile(w.unlockPath, []byte(w.name+"\n"), 0644)
	if wasHeld {
		log.Printf("[wakelock] released %s (shutdown)", w.name)
	}
}

// isUSBHostAttachedDefault reports whether a USB data host has configured the gadget.
// Returns false when unplugged, connected to a charging-only wall adapter (USB_DCP),
// or when the USB host has suspended the bus.
func isUSBHostAttachedDefault(netIface string) bool {
	return isUSBHostAttached(defaultUDCRootPath, defaultAndroidUSBStatePath, defaultNetClassRootPath, netIface)
}

func isUSBHostAttached(udcRoot, androidUSBStatePath, netClassRoot, netIface string) bool {
	// 1. Primary: standard Linux USB Gadget UDC state (/sys/class/udc/*/state).
	//    - Unplugged / wall charger (USB_DCP): "not attached"
	//    - Host suspended:                     "suspended"
	//    - PC host active:                     "configured"
	if udcRoot != "" {
		if entries, err := os.ReadDir(udcRoot); err == nil {
			sawState := false
			for _, ent := range entries {
				raw, rerr := os.ReadFile(filepath.Join(udcRoot, ent.Name(), "state"))
				if rerr != nil {
					continue
				}
				sawState = true
				if strings.EqualFold(strings.TrimSpace(string(raw)), "configured") {
					return true
				}
			}
			if sawState {
				return false
			}
		}
	}

	// 2. Fallback: Android gadget state (/sys/class/android_usb/android0/state).
	if androidUSBStatePath != "" {
		if raw, err := os.ReadFile(androidUSBStatePath); err == nil {
			return strings.EqualFold(strings.TrimSpace(string(raw)), "CONFIGURED")
		}
	}

	// 3. Last-resort fallback: USB netdev carrier (/sys/class/net/<iface>/carrier).
	if netClassRoot != "" && isValidLinuxIfaceName(netIface) {
		if raw, err := os.ReadFile(filepath.Join(netClassRoot, netIface, "carrier")); err == nil {
			return strings.TrimSpace(string(raw)) == "1"
		}
	}

	return false
}
