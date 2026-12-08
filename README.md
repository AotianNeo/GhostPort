<div align="center">

# GhostPort

**Turn a rooted Android phone into a zero-copy bootable USB drive, 1000 Hz precision touchpad & keyboard, and full-spectrum USB gadget controller — in a single ~1 MB APK.**

<p>
  <strong>English</strong> ·
  <a href="README.zh-CN.md">简体中文</a> ·
  <a href="README.ja.md">日本語</a>
</p>

<p>
  <a href="https://github.com/AotianNeo/GhostPort/actions/workflows/ci.yml"><img src="https://github.com/AotianNeo/GhostPort/actions/workflows/ci.yml/badge.svg" alt="CI" /></a>
  <a href="https://github.com/AotianNeo/GhostPort/releases/latest"><img src="https://img.shields.io/github/v/release/AotianNeo/GhostPort?style=flat-square&color=111827" alt="Latest Release" /></a>
  <img src="https://img.shields.io/badge/license-MIT-111827?style=flat-square" alt="MIT License" />
  <img src="https://img.shields.io/badge/android-11%E2%80%9316%20(Root)-111827?style=flat-square" alt="Android 11 to 16 Root" />
  <img src="https://img.shields.io/badge/engine-Go%20arm64%20FunctionFS-111827?style=flat-square" alt="Go arm64 FunctionFS" />
  <img src="https://img.shields.io/badge/build-zero%20Gradle-111827?style=flat-square" alt="Zero Gradle" />
</p>

</div>

---

GhostPort replaces legacy DriveDroid setups, flaky USB mass-storage scripts, and external crash-cart peripherals with a self-contained native Android app backed by a userspace Go FunctionFS engine. Boot bare-metal servers or 15-year-old BIOS workstations straight from raw ISO files without unpacking them, then control the machine with a 1000 Hz Precision Touchpad and full F1–F12 keyboard over the exact same USB cable.

No KernelSU or Magisk module. No `sepolicy` patches. No Gradle. One ~1 MB APK.

## Screenshots

<div align="center">
<table>
  <tr>
    <td align="center" valign="top">
      <img src="docs/screenshots/en_boot.png" width="260" alt="GhostPort Boot tab — zero-copy virtual FAT32 and ISO mounting" />
      <br />
      <strong>Boot</strong>
      <br />
      <sub>Zero-copy vFAT32 / DVD / HDD multi-LUN mounting</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/en_input.png" width="260" alt="GhostPort Input tab — 1000 Hz precision touchpad and F1-F12 keyboard" />
      <br />
      <strong>Input</strong>
      <br />
      <sub>1000 Hz PTP / Apple Trackpad &amp; F1–F12 keyboard</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/en_system.png" width="260" alt="GhostPort System tab — USB modes, charge control, and diagnostics" />
      <br />
      <strong>System</strong>
      <br />
      <sub>USB modes, charge suspension &amp; live diagnostics</sub>
    </td>
  </tr>
</table>
</div>

## Engineering Highlights

### Zero-Copy Virtual FAT32 Boot Drive

Most stock Android kernels and legacy BIOSes struggle with USB optical emulation (`CD-ROM` / 2048-byte sectors), forcing users to unpack ISOs onto physical FAT32 partitions. GhostPort solves this in userspace:

- **On-the-fly UDF 1.02+ and ISO9660/Joliet synthesis**: A pure-Go FunctionFS block engine parses raw `.iso` files directly and exposes them as a standard 512-byte sector MBR + FAT32 USB-HDD without unpacking or duplicating a single byte on storage.
- **Dual BIOS + UEFI boot**: Synthesizes a 16-bit real-mode MBR and Windows `BOOTMGR` VBR alongside native UEFI boot paths, booting Windows installers, WinPE, and Linux live images cleanly.
- **Multi-LUN flexibility**: Mount up to 8 concurrent LUNs in Virtual FAT32 (`fat32`), Optical (`dvd`, 2048 B sectors), or Raw Disk (`disk`, 512 B sectors, read-only or read-write) modes, or create blank `FAT32`, `exFAT`, `ext4`, and `RAW` images directly on the phone.

### Legacy BIOS & Ancient Hardware Hardening

Real-world crash-cart work happens on unforgiving firmware, not just modern laptops. GhostPort's pure boot profile is engineered specifically for picky EHCI and legacy BIOS stacks:

- **Strict single-interface pure boot mode**: Exposes Interface 0 only, clears Microsoft `os_desc` descriptors, and uses a standard Bulk-Only Transport mass-storage layout so pre-boot firmware never chokes on composite descriptors.
- **USB 2.0 High-Speed (`200 mA`) default**: Avoids port over-current rejection and SuperSpeed enumeration failures on legacy motherboards, with an optional toggle for USB 3.x SuperSpeed when needed.
- **Zero-STALL SCSI compliance**: Returns immediate `TEST UNIT READY` GOOD status, implements native `MODE SENSE Page 0x05` Flexible Disk geometry, and pads metadata replies to exact host transfer lengths without STALLing — eliminating EHCI Data Toggle desynchronization verified on legacy Intel 2nd-Gen Core hardware (Dell OptiPlex 390 BIOS).
- **8 MiB zero-allocation async prefetch cache**: Keeps sequential reads saturated across USB 2.0 High-Speed bulk transfers.
- **`GODEBUG=asyncpreemptoff=1`**: Prevents the Go runtime's `SIGURG` asynchronous preemption signals from interrupting blocking Linux FunctionFS endpoint I/O with `EINTR` and aborting active USB packets.

### Ultra-High-Polling Precision Touchpad & Hardware Keyboard

GhostPort turns the touchscreen into a low-latency USB HID input console over either dedicated HID or composite (boot drive + HID on one cable) mode:

- **Windows Precision Touchpad (PTP)**: Native 5-finger multi-touch HID collection (`Usage Page 0x0D`, `Usage 0x05`) with a 256-byte Microsoft THQA feature certification blob, ClickPad capability and selective reporting descriptors, mouse fallback collection, and **1000 Hz** USB polling (`bInterval=4` HS / `bInterval=1` FS).
- **Apple Magic Trackpad 2 Mode**: Presents `0x05AC:0x0265` with native macOS multitouch feature activation and 1000 Hz polling.
- **Universal Boot Mouse & BIOS Keyboard**: Pre-boot-safe HID boot keyboard and 3-button scroll wheel mouse with `no_out_endpoint=1` so BIOS, UEFI, and macOS never block on LED output reports.
- **Unbuffered digitizer pipeline**: Android `requestUnbufferedDispatch` combined with historical `MotionEvent` batch sampling unlocks full gaming-phone touch rates (**240 Hz – 1000 Hz**) streamed over a persistent `TCP_NODELAY` binary socket (36-byte fixed little-endian frames on `127.0.0.1:22293` for 5-finger PTP/Apple; 4-byte fast-path on `127.0.0.1:22292` for boot mouse).
- **Complete workstation input**: Full **F1–F12** function row, BIOS/navigation keys (`Esc`, `Del`, `Tab`, `Ctrl+Alt+Del`), sticky modifiers (`Ctrl`, `Alt`, `Shift`, `Win/⌘`), and direct string typing.

### Standalone Single APK (~1 MB, Zero Module)

- **Self-bootstrapping runtime**: Embeds the static `linux/arm64` Go engine (`assets/ghostport-engine`) and privileged daemon DEX (`assets/ghostport-ctl.dex`) directly inside the APK. Grant Root once and GhostPort deploys itself into `/data/adb/ghostport` — no KernelSU/Magisk module zip and no reboot required.
- **Android 16 / HyperOS 3 freezer escape**: The detached supervisor moves `ghostport_ctl` and `ghostport-engine` out of app cgroups across all 5 hierarchies (`0::/`, `blkio:/`, `top-app`, `oom_score_adj=-1000`), surviving aggressive vendor app freezing, with `BOOT_COMPLETED` auto-start and `system_server` `linkToDeath` recovery.
- **Full USB controller built in**: Instant switching across `Charging`, `MTP`, `PTP`, `RNDIS`, and driverless macOS `NCM` USB networking, hardware charge suspension for long desk sessions, Quick Settings tile, Termux CLI (`ghostport`), and 5 built-in languages (English, Simplified Chinese, Traditional Chinese, Japanese, and Korean).

## Benchmarks

Measured on real hardware over USB 2.0 High-Speed reading a full **3.54 GiB / 42-file Windows Server 2022 ISO** end-to-end:

| Metric | GhostPort Go FunctionFS (`vFAT32`) | Linux Kernel `f_mass_storage` |
| :--- | :--- | :--- |
| Sustained read throughput | **36.76 MB/s** (+5.4%) | 34.87 MB/s |
| USB bus resets / EHCI STALL desyncs | **0** | 0 |
| Integrity across all 42 files | **100% bit-for-bit SHA-256 parity** | 100% bit-for-bit SHA-256 parity |
| Extra storage for ISO unpacking | **0 B** (zero-copy synthesis) | Requires unpacked FAT32 image |
| Legacy BIOS boot (Dell OptiPlex 390) | **Verified** (MBR + `BOOTMGR` VBR & UEFI) | Optical/HDD compatibility varies |

## Architecture

```text
+-------------------------------------------------------------------------+
|                      Android App (io.ghostport.app)                     |
|    Native UI (Boot / Input / System) · Unbuffered Touch · QS Tile       |
|    Bundled assets: ghostport-engine (arm64) + ghostport-ctl.dex         |
+---------------------+---------------------------------+-----------------+
                      |                                 |
    HTTP/JSON-RPC (127.0.0.1:22291)        TCP_NODELAY Binary Stream
    Header: X-GhostPort-Token              :22292 (4B Mouse) / :22293 (36B 5F)
                      |                                 |
                      v                                 v
+-------------------------------------+ +---------------------------------+
|   Privileged Daemon (root)          | |   Go FunctionFS Engine (arm64)  |
|   ghostport_ctl (app_process)       | |   ghostport-engine              |
|   - ConfigFS & USB HAL control      | |   GODEBUG=asyncpreemptoff=1     |
|   - 5-cgroup freezer escape         | |   1. Storage (--ffs ghostport)  |
|   - Boot mouse + HID keyboard       | |      UDF/ISO9660 -> vFAT32      |
|   - USB modes (MTP/PTP/RNDIS/NCM)   | |      8 MiB async prefetch       |
|   - Charge suspend & self-heal      | |   2. HID (--hid-mode ptp|apple) |
|   - Termux CLI (`ghostport`)        | |      Win PTP / Apple Trackpad 2 |
+------------------+------------------+ +----------------+----------------+
                   |                                     |
                   | ConfigFS (/config/usb_gadget/g1)    | FunctionFS
                   | ffs.ghostport / ffs.gphid / hidg    | /dev/usb-ffs/*
                   v                                     v
+-------------------------------------------------------------------------+
|               Linux USB Gadget Subsystem (DWC3 / UDC)                   |
+------------------------------------+------------------------------------+
                                     |
                                 USB Cable
                                     v
           Legacy BIOS · UEFI · Windows · macOS · Linux Host
```

## Requirements & Installation

### Requirements

- A rooted `arm64-v8a` Android device running **Android 11–16** (API 30+), rooted with KernelSU, Magisk, or APatch.
- A kernel with Linux USB Gadget ConfigFS and FunctionFS support (standard on modern Qualcomm, MediaTek, and GKI Android kernels).

### Install

1. Download `GhostPort.apk` from [Releases](https://github.com/AotianNeo/GhostPort/releases) (or build from source below).
2. Install the APK and open **GhostPort**.
3. Grant Root access when prompted. GhostPort extracts its embedded Go engine and controller DEX into `/data/adb/ghostport`, escapes the cgroup freezer, and starts immediately — no flashing or reboot needed.

## Build from Source

GhostPort intentionally avoids Gradle and heavy IDE dependencies. The entire Go engine, root daemon DEX, Android resources, and signed APK build in seconds using standard CLI tools.

### Prerequisites

- **Go 1.22+** (`go`)
- **JDK 11+** (`javac`, `keytool`)
- **Android SDK Command-Line Tools** (`aapt2`, `d8`, `zipalign`, `apksigner`, and `platforms/android-36/android.jar` or API 30+)
- `zip`

### Build

```bash
git clone https://github.com/AotianNeo/GhostPort.git
cd GhostPort
./build.sh
```

Build outputs are written to `dist/`:

- `dist/GhostPort.apk` — self-contained signed APK (~1 MB)
- `dist/ghostport-engine` — standalone `linux/arm64` Go engine binary
- `dist/ghostport-ctl.dex` — standalone daemon & CLI DEX

By default, `./build.sh` generates a local development keystore (`ghostport-dev.keystore`, ignored by git) if one does not exist. For release signing, supply:

```bash
GHOSTPORT_KEYSTORE=/path/to/release.keystore \
GHOSTPORT_KEY_ALIAS=release \
GHOSTPORT_STORE_PASS=... \
GHOSTPORT_KEY_PASS=... \
./build.sh
```

### Deploy over Termux SSH

```bash
./deploy.sh 192.168.1.138
```

`deploy.sh` uploads `dist/GhostPort.apk` over SSH (default host `192.168.1.138`, port `8022`, overridable via `GHOSTPORT_SSH_PORT` and `GHOSTPORT_SSH_KEY`), stops any legacy `fixdd`/`usbdeck`/`ghostport` daemons, installs the APK via `pm install -r -g`, and launches `io.ghostport.app/.MainActivity`.

## CLI & Local API

When running, GhostPort installs a Termux CLI wrapper at `/data/data/com.termux/files/usr/bin/ghostport` (with a `usb-mode` alias for compatibility):

```bash
# Inspect USB gadget, LUN, HID, and power status
ghostport status --json

# Mount an ISO as a zero-copy virtual FAT32 boot drive (pure single-interface mode)
ghostport mount /sdcard/Download/WinServer2022.iso --lun 0 --fat32 --pure

# Mount a raw read-write disk image alongside existing LUNs
ghostport mount /sdcard/GhostPort/tools.img --lun 1 --disk --rw --pure

# Unmount a specific LUN or all LUNs
ghostport unmount 0
ghostport unmount all

# Create a blank formatted disk image
ghostport mkimg tools.img 256 fat32 GHOSTPORT

# Switch USB modes or toggle battery charge suspension
ghostport charging | mtp | ptp | rndis | ncm | heal
ghostport charge off | on | status

# Control HID input from the shell
ghostport hid on --composite
ghostport hid key ctrl+alt+del
ghostport hid type "ip a\n"
```

### Loopback API Summary

| Endpoint / Port | Protocol | Purpose |
| :--- | :--- | :--- |
| `127.0.0.1:22291` | HTTP / JSON-RPC (`X-GhostPort-Token`) | Status, mount/unmount, USB modes, HID control, image management, charge control, diagnostics |
| `127.0.0.1:22292` | `TCP_NODELAY` binary (`<token>\n` -> `OK\n`) | 4-byte Universal Boot Mouse frames (`buttons, dx, dy, wheel`) |
| `127.0.0.1:22293` | `TCP_NODELAY` binary (`<token>\n` -> `OK\n`) | 36-byte LE 5-finger PTP / Apple Magic Trackpad 2 frames |

## Repository Structure

```text
GhostPort/
├── engine/      # Pure-Go linux/arm64 FunctionFS storage (vFAT32/DVD/HDD) & HID (PTP/Apple) engine
├── daemon/      # Privileged Android ConfigFS/HAL controller, RPC server & CLI (ghostport-ctl.dex)
├── app/         # Native zero-dependency Android UI, unbuffered touchpad, QS tile & 5-language resources
├── stubs/       # Compile-only hidden Android framework API stubs
├── docs/        # Documentation assets and screenshots
├── build.sh     # Zero-Gradle build pipeline -> dist/GhostPort.apk
├── deploy.sh    # Termux SSH deployment helper
└── LICENSE      # MIT License
```

## License

GhostPort is released under the [MIT License](LICENSE). Copyright (c) 2026 AotianNeo.
