<div align="center">

# GhostPort

**Turn a rooted Android phone into a USB 3.0 Virtual Ventoy drive, zero-copy virtual USB disk, self-owned VPN-ready USB network adapter (NCM/RNDIS), and 1000 Hz Windows/Mac trackpad & F1–F12 keyboard — in a single ~1.8 MB APK.**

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
</p>

</div>

---

## Screenshots

<div align="center">
<table>
  <tr>
    <td align="center" valign="top">
      <img src="docs/screenshots/en_boot.png" width="260" alt="GhostPort Boot tab — Virtual Ventoy, Map Folder, and ISO mounting" />
      <br />
      <strong>Boot</strong>
      <br />
      <sub>Virtual Ventoy, folder mapping &amp; ISO mounting</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/en_input.png" width="260" alt="GhostPort Input tab — 1000 Hz trackpad and F1-F12 keyboard" />
      <br />
      <strong>Input</strong>
      <br />
      <sub>Windows / Apple trackpad &amp; F1–F12 keyboard</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/en_system.png" width="260" alt="GhostPort System tab — USB modes and charge control" />
      <br />
      <strong>System</strong>
      <br />
      <sub>USB modes, charge pause &amp; language</sub>
    </td>
  </tr>
</table>
</div>

## Features

- **USB 3.0 SuperSpeed Virtual Storage & Virtual Ventoy (Read-Only or Writable)** — Defaults to **USB 3.0 SuperSpeed (`super-speed-plus`, `bMaxBurst=15`)** with slab read-ahead prefetching and pinned bulk threads (~270–290 MB/s, matching kernel zero-copy speed) plus automatic USB 2.0 fallback in Pure BIOS mode. Point to your ISO folder once and pick which OS to boot right on the PC screen with full UEFI/Legacy BIOS support, >4 GB files, and optional **Read-Write** mode to drop ISOs or edit `ventoy.json` straight from PC/Mac.
- **Multi-Mode USB Composite Matrix** — Stack multiple USB roles simultaneously over one cable, such as **Ventoy + NCM + ADB**, **Ventoy + RNDIS + ADB + Trackpad**, or **exFAT RW + ADB + Trackpad**. Toggle NCM, RNDIS, ADB, MTP, and Windows Precision Touchpad independently without ejecting your active virtual drive.
- **Map Any Folder as a Virtual USB Drive** — Expose any Android folder on the fly as a read-write or read-only **exFAT** (>4 GB files) or **FAT32** USB drive recognized natively by Windows, macOS Finder, Linux, BIOS, and UEFI. Writes from PC sync straight back into the folder.
- **Zero-Copy ISO & Disk Mounting** — Boot raw Windows, Linux, and WinPE ISOs directly as Virtual FAT32, DVD-ROM, or Raw Disk (up to 8 LUNs), or create blank formatted images directly on the phone.
- **1000 Hz Windows & Mac Trackpad + Full Keyboard** — Emulates a native **Windows Precision Touchpad**, **Apple Magic Trackpad 2** (macOS multi-touch & momentum scroll), or universal BIOS mouse with full **tap-to-click** (1-finger left, 2-finger right, tap-and-drag), automatic **Xiaomi HyperOS / MIUI 3-finger screenshot guard**, and a complete **F1–F12** keyboard with sticky modifiers.
- **Self-Owned High-Performance USB Networking (NCM & RNDIS) with Auto-VPN Sharing** — Completely independent of Android `TetheringManager`, `IpServer`, `DhcpServer`, and broken Qualcomm `gsi.rndis`. Uses zero-copy kernel `ncm.gp0` (SuperSpeed, `qmult=10`, `WINNCM` driverless) as primary NCM data plane, and a pure-Go FunctionFS RNDIS 1.0 / NCM 1.0 fallback accelerated by **`veth + AF_PACKET PACKET_MMAP`** shared rings and **16-deep Linux AIO** concurrent USB queues. Includes an isolated Go DHCPv4 server (`192.168.177.0/24`) and dynamic policy routing (`table 177` + TCPMSS clamping) that automatically routes PC/Mac traffic through the phone's active VPN (`tun*`/`wg*`/`tailscale*`) with seamless Wi-Fi/cellular fallback.
- **USB-C Role Control, iPadOS Stability & Power Management** — Prevents USB-C DRP host-flips with automatic Device-role recovery and manual **Data Role (Auto / Device / Host)** & **Power Role (Sink / Source)** controls, switches instantly between Charging, MTP, PTP, RNDIS, and NCM, pauses USB charging during long sessions, and includes a Quick Settings tile.
- **One ~1.8 MB Standalone APK** — No KernelSU or Magisk module, no flashing, no reboot. Built-in support for English, Simplified Chinese, Traditional Chinese, Japanese, and Korean.

## Quick Start

**Requirements:** A rooted `arm64-v8a` device running **Android 11–16** (KernelSU, Magisk, or APatch).

1. Download `GhostPort.apk` from [Releases](https://github.com/AotianNeo/GhostPort/releases).
2. Install and open **GhostPort**, then grant Root permission once.
3. Plug into any PC or Mac via USB to mount ISOs, map folders, boot Virtual Ventoy, or control input.

## CLI Usage

GhostPort includes a Termux CLI (`ghostport`):

```bash
# Check live status
ghostport status

# Install official Ventoy core once and boot your ISO folder (optional --rw / --ncm / --adb)
ghostport ventoy install auto
ghostport ventoy mount /sdcard/GhostPort --rw --ncm

# Stack or toggle NCM, RNDIS, ADB, MTP, and HID dynamically on top of any active mode
ghostport composite --ncm --adb --ptp
ghostport adb on | off

# Map any folder as a writable (or read-only) virtual exFAT / FAT32 USB drive
ghostport mount-dir /sdcard/Download --exfat --rw
ghostport mount-dir /sdcard/GhostPort --fat32 --rw

# Mount an ISO directly or eject all virtual drives
ghostport mount /sdcard/GhostPort/Win11.iso --fat32
ghostport unmount all

# Switch USB modes or toggle Virtual Input
ghostport mtp | rndis | ncm | charging
ghostport hid on --apple   # or --ptp / --mouse
```

## Build from Source

No Gradle required. Install **Go 1.22+**, **JDK 11+**, **Android SDK Command-Line Tools** (API 30+), and `zip`:

```bash
git clone https://github.com/AotianNeo/GhostPort.git
cd GhostPort
./build.sh
```

The signed standalone APK is written to `dist/GhostPort.apk`.

## License

MIT License — Copyright (c) 2026 AotianNeo. See [LICENSE](LICENSE).
