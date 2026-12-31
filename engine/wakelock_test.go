package main

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

func TestUSBWakeLockLifecycle(t *testing.T) {
	dir := t.TempDir()
	lockFile := filepath.Join(dir, "wake_lock")
	unlockFile := filepath.Join(dir, "wake_unlock")

	wl := newUSBWakeLockAt("ghostport_storage", lockFile, unlockFile)

	// Construction must NOT acquire the lock and must clear any stale lock.
	if wl.IsHeld() {
		t.Fatalf("expected wakelock NOT held at startup")
	}
	if _, err := os.Stat(lockFile); !os.IsNotExist(err) {
		t.Fatalf("expected wake_lock file untouched at startup, got err=%v", err)
	}
	if raw, err := os.ReadFile(unlockFile); err != nil || strings.TrimSpace(string(raw)) != "ghostport_storage" {
		t.Fatalf("expected startup stale-lock cleanup write, got raw=%q err=%v", string(raw), err)
	}

	// Repeated SetActive(false) while unlocked must be a no-op.
	_ = os.Remove(unlockFile)
	wl.SetActive(false, "FUNCTIONFS_DISABLE")
	if _, err := os.Stat(unlockFile); !os.IsNotExist(err) {
		t.Fatalf("expected redundant SetActive(false) to skip sysfs write")
	}

	// USB host configured -> acquire lock.
	wl.SetActive(true, "FUNCTIONFS_ENABLE")
	if !wl.IsHeld() {
		t.Fatalf("expected wakelock held after SetActive(true)")
	}
	if raw, err := os.ReadFile(lockFile); err != nil || strings.TrimSpace(string(raw)) != "ghostport_storage" {
		t.Fatalf("expected wake_lock write, got raw=%q err=%v", string(raw), err)
	}

	// Repeated SetActive(true) while already held must not rewrite sysfs.
	_ = os.Remove(lockFile)
	wl.SetActive(true, "FUNCTIONFS_RESUME")
	if _, err := os.Stat(lockFile); !os.IsNotExist(err) {
		t.Fatalf("expected redundant SetActive(true) to skip sysfs write")
	}

	// USB suspended / unplugged -> release lock immediately.
	wl.SetActive(false, "FUNCTIONFS_SUSPEND")
	if wl.IsHeld() {
		t.Fatalf("expected wakelock released after SetActive(false)")
	}
	if raw, err := os.ReadFile(unlockFile); err != nil || strings.TrimSpace(string(raw)) != "ghostport_storage" {
		t.Fatalf("expected wake_unlock write, got raw=%q err=%v", string(raw), err)
	}

	// Re-acquire on USB resume, then Close() must release and block future acquisitions.
	wl.SetActive(true, "FUNCTIONFS_RESUME")
	if !wl.IsHeld() {
		t.Fatalf("expected wakelock re-acquired on resume")
	}
	_ = os.Remove(unlockFile)
	wl.Close()
	if wl.IsHeld() {
		t.Fatalf("expected wakelock released on Close()")
	}
	if raw, err := os.ReadFile(unlockFile); err != nil || strings.TrimSpace(string(raw)) != "ghostport_storage" {
		t.Fatalf("expected Close() to write wake_unlock, got raw=%q err=%v", string(raw), err)
	}

	_ = os.Remove(lockFile)
	wl.SetActive(true, "late_event_after_close")
	if wl.IsHeld() {
		t.Fatalf("expected Close() to block subsequent SetActive(true)")
	}
	if _, err := os.Stat(lockFile); !os.IsNotExist(err) {
		t.Fatalf("expected no wake_lock write after Close()")
	}
}

func TestIsUSBHostAttachedSysfsMatrix(t *testing.T) {
	t.Run("UDC not attached (unplugged or wall charger DCP)", func(t *testing.T) {
		dir := t.TempDir()
		udcDir := filepath.Join(dir, "udc", "a600000.dwc3")
		_ = os.MkdirAll(udcDir, 0755)
		_ = os.WriteFile(filepath.Join(udcDir, "state"), []byte("not attached\n"), 0644)
		// Even if carrier or android_usb says something else, authoritative UDC "not attached" wins.
		netDir := filepath.Join(dir, "net", "usb0")
		_ = os.MkdirAll(netDir, 0755)
		_ = os.WriteFile(filepath.Join(netDir, "carrier"), []byte("1\n"), 0644)

		if isUSBHostAttached(filepath.Join(dir, "udc"), filepath.Join(dir, "android_state"), filepath.Join(dir, "net"), "usb0") {
			t.Fatalf("expected false when UDC state is 'not attached'")
		}
	})

	t.Run("UDC suspended (PC sleeping)", func(t *testing.T) {
		dir := t.TempDir()
		udcDir := filepath.Join(dir, "udc", "a600000.dwc3")
		_ = os.MkdirAll(udcDir, 0755)
		_ = os.WriteFile(filepath.Join(udcDir, "state"), []byte("suspended\n"), 0644)

		if isUSBHostAttached(filepath.Join(dir, "udc"), "", "", "usb0") {
			t.Fatalf("expected false when UDC state is 'suspended'")
		}
	})

	t.Run("UDC configured (PC host active)", func(t *testing.T) {
		dir := t.TempDir()
		udcDir := filepath.Join(dir, "udc", "a600000.dwc3")
		_ = os.MkdirAll(udcDir, 0755)
		_ = os.WriteFile(filepath.Join(udcDir, "state"), []byte("configured\n"), 0644)

		if !isUSBHostAttached(filepath.Join(dir, "udc"), "", "", "usb0") {
			t.Fatalf("expected true when UDC state is 'configured'")
		}
	})

	t.Run("Multi-UDC: one not attached, one configured", func(t *testing.T) {
		dir := t.TempDir()
		_ = os.MkdirAll(filepath.Join(dir, "udc", "udc0"), 0755)
		_ = os.MkdirAll(filepath.Join(dir, "udc", "udc1"), 0755)
		_ = os.WriteFile(filepath.Join(dir, "udc", "udc0", "state"), []byte("not attached\n"), 0644)
		_ = os.WriteFile(filepath.Join(dir, "udc", "udc1", "state"), []byte("configured\n"), 0644)

		if !isUSBHostAttached(filepath.Join(dir, "udc"), "", "", "usb0") {
			t.Fatalf("expected true when any UDC is 'configured'")
		}
	})

	t.Run("Fallback to android_usb state when UDC dir missing", func(t *testing.T) {
		dir := t.TempDir()
		stPath := filepath.Join(dir, "state")
		_ = os.WriteFile(stPath, []byte("DISCONNECTED\n"), 0644)
		if isUSBHostAttached(filepath.Join(dir, "missing_udc"), stPath, "", "usb0") {
			t.Fatalf("expected false for DISCONNECTED")
		}
		_ = os.WriteFile(stPath, []byte("CONFIGURED\n"), 0644)
		if !isUSBHostAttached(filepath.Join(dir, "missing_udc"), stPath, "", "usb0") {
			t.Fatalf("expected true for CONFIGURED")
		}
	})

	t.Run("Fallback to netdev carrier when UDC and android_usb missing", func(t *testing.T) {
		dir := t.TempDir()
		netDir := filepath.Join(dir, "net", "usb0")
		_ = os.MkdirAll(netDir, 0755)
		_ = os.WriteFile(filepath.Join(netDir, "carrier"), []byte("0\n"), 0644)
		if isUSBHostAttached(filepath.Join(dir, "no_udc"), filepath.Join(dir, "no_and"), filepath.Join(dir, "net"), "usb0") {
			t.Fatalf("expected false when carrier=0")
		}
		_ = os.WriteFile(filepath.Join(netDir, "carrier"), []byte("1\n"), 0644)
		if !isUSBHostAttached(filepath.Join(dir, "no_udc"), filepath.Join(dir, "no_and"), filepath.Join(dir, "net"), "usb0") {
			t.Fatalf("expected true when carrier=1")
		}
	})
}

func TestLoadNetControlFollowVPN(t *testing.T) {
	dir := t.TempDir()
	ctrl := filepath.Join(dir, ".net_control.json")

	if _, ok := loadNetControlFollowVPN(ctrl); ok {
		t.Fatalf("expected missing control file to return ok=false")
	}
	_ = os.WriteFile(ctrl, []byte(`{"follow_vpn":false}`), 0600)
	if v, ok := loadNetControlFollowVPN(ctrl); !ok || v {
		t.Fatalf("expected follow_vpn=false ok=true, got v=%v ok=%v", v, ok)
	}
	_ = os.WriteFile(ctrl, []byte(`{"follow_vpn":true}`), 0600)
	if v, ok := loadNetControlFollowVPN(ctrl); !ok || !v {
		t.Fatalf("expected follow_vpn=true ok=true, got v=%v ok=%v", v, ok)
	}
	_ = os.WriteFile(ctrl, []byte(`{}`), 0600)
	if _, ok := loadNetControlFollowVPN(ctrl); ok {
		t.Fatalf("expected omitted follow_vpn field to return ok=false")
	}
}

func TestStorageEp0LoopUSBGatedWakeLock(t *testing.T) {
	var pipeFds [2]int
	if err := syscall.Pipe(pipeFds[:]); err != nil {
		t.Fatalf("syscall.Pipe: %v", err)
	}
	defer syscall.Close(pipeFds[0])
	defer syscall.Close(pipeFds[1])

	dir := t.TempDir()
	wl := newUSBWakeLockAt("ghostport_storage", filepath.Join(dir, "wake_lock"), filepath.Join(dir, "wake_unlock"))
	eng := &botEngine{
		ep0Fd:    pipeFds[0],
		wakeLock: wl,
	}
	eng.stateCond = sync.NewCond(&eng.stateMu)

	done := make(chan struct{})
	go func() {
		defer close(done)
		eng.runEp0Loop()
	}()

	sendEvent := func(evType byte) {
		var ev [12]byte
		ev[8] = evType
		if _, err := syscall.Write(pipeFds[1], ev[:]); err != nil {
			t.Fatalf("write ep0 event %d: %v", evType, err)
		}
	}
	waitHeld := func(want bool) {
		deadline := time.Now().Add(500 * time.Millisecond)
		for time.Now().Before(deadline) {
			if wl.IsHeld() == want {
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
		t.Fatalf("wl.IsHeld() = %v, want %v", wl.IsHeld(), want)
	}

	// BIND without USB host -> must remain unlocked
	sendEvent(ffsEventBind)
	time.Sleep(20 * time.Millisecond)
	if wl.IsHeld() {
		t.Fatalf("wakelock must not be held on FUNCTIONFS_BIND before ENABLE")
	}

	// ENABLE -> acquire
	sendEvent(ffsEventEnable)
	waitHeld(true)

	// SUSPEND -> release
	sendEvent(ffsEventSuspend)
	waitHeld(false)

	// RESUME -> acquire
	sendEvent(ffsEventResume)
	waitHeld(true)

	// DISABLE (cable unplugged) -> release
	sendEvent(ffsEventDisable)
	waitHeld(false)

	// Clean exit -> ensure ep0 loop terminates cleanly and lock stays released
	eng.stopping.Store(true)
	_ = syscall.Close(pipeFds[1])
	<-done
	if wl.IsHeld() {
		t.Fatalf("wakelock must be released after ep0 loop exit")
	}
}
