<div align="center">

# GhostPort

**一个约 1.8 MB 的独立 APK，把已 Root 的安卓手机变成 USB 3.0 虚拟 Ventoy 启动盘、零拷贝虚拟移动硬盘、自研可走手机 VPN 的 USB 网卡（NCM/RNDIS），以及 1000 Hz Windows/Mac 触控板与全功能键盘。**

<p>
  <a href="README.md">English</a> ·
  <strong>简体中文</strong> ·
  <a href="README.ja.md">日本語</a>
</p>

<p>
  <a href="https://github.com/AotianNeo/GhostPort/actions/workflows/ci.yml"><img src="https://github.com/AotianNeo/GhostPort/actions/workflows/ci.yml/badge.svg" alt="CI 状态" /></a>
  <a href="https://github.com/AotianNeo/GhostPort/releases/latest"><img src="https://img.shields.io/github/v/release/AotianNeo/GhostPort?style=flat-square&color=111827" alt="最新版本" /></a>
  <img src="https://img.shields.io/badge/license-MIT-111827?style=flat-square" alt="MIT 协议" />
  <img src="https://img.shields.io/badge/android-11%E2%80%9316%20(Root)-111827?style=flat-square" alt="Android 11 至 16 Root" />
</p>

</div>

---

## 界面预览

<div align="center">
<table>
  <tr>
    <td align="center" valign="top">
      <img src="docs/screenshots/zh_boot.png" width="260" alt="GhostPort 启动盘页面 — 虚拟 Ventoy、映射文件夹与 ISO 挂载" />
      <br />
      <strong>启动盘</strong>
      <br />
      <sub>虚拟 Ventoy、文件夹映射与 ISO 挂载</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/zh_input.png" width="260" alt="GhostPort 触控键鼠页面 — 1000 Hz 触控板与 F1-F12 键盘" />
      <br />
      <strong>触控键鼠</strong>
      <br />
      <sub>Windows / 苹果触控板与 F1–F12 键盘</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/zh_system.png" width="260" alt="GhostPort 更多页面 — USB 模式、停充与语言切换" />
      <br />
      <strong>更多</strong>
      <br />
      <sub>USB 模式、停充保护与多语言</sub>
    </td>
  </tr>
</table>
</div>

## 核心功能

- **USB 3.0 高速虚拟存储与虚拟 Ventoy（只读 / 可写）** — 默认开启 **USB 3.0 SuperSpeed（`bMaxBurst=15`）**，配合分片预读与批量线程亲和调度，速度达 ~270–290 MB/s（贴平内核零拷贝极限），纯 BIOS 模式下自动回退 USB 2.0 兼容。指向手机里的 ISO 文件夹即可在开机菜单选系统，无需复制解压，支持 >4 GB 镜像及 UEFI / BIOS 双启，支持**可写模式**直接从电脑拖入新 ISO 或编辑 `ventoy.json`。
- **多模式 USB 任意组合** — 一根数据线同时开启多种 USB 角色，例如 **Ventoy + NCM + ADB**、**Ventoy + RNDIS + ADB + 触控板** 或 **exFAT 读写盘 + ADB + 触控板**。NCM、RNDIS、ADB、MTP 与精确式触控板均可独立叠加或关闭，互不打断。
- **任意文件夹映射为可读写虚拟 U 盘** — 零拷贝将手机任意文件夹直接映射为标准 **exFAT**（支持 >4 GB 大文件）或 **FAT32** 虚拟磁盘，支持只读或**可写实时同步落盘**，Windows 分配真实盘符、macOS 访达免驱直挂、Linux / BIOS / UEFI 通用识别。
- **零拷贝 ISO 与多 LUN 挂载** — 直接挂载原始 Windows、Linux 与 WinPE 镜像为虚拟 FAT32 启动盘、DVD-ROM 光驱或原始硬盘（最多 8 个 LUN），内置手机端空白镜像创建。
- **1000 Hz Windows / Mac 触控板与全键盘** — 原生模拟 **Windows 精确式触控板**、**Apple 妙控板 2**（macOS 原生手势与双指惯性滚动）以及 BIOS 通用键鼠，全面支持**轻触点击**（单指左键、双指右键、轻点拖拽）与**小米 HyperOS / MIUI 触控板三指截屏自动屏蔽**，配备完整 **F1–F12** 功能键与粘滞修饰键。
- **自研高速 USB 网卡（NCM / RNDIS）与自动 VPN 共享** — 完全摆脱 Android 系统 `TetheringManager` 与高通 `gsi.rndis` 缺陷：NCM 主通道采用零拷贝内核 `ncm.gp0`（SuperSpeed + `WINNCM` 免驱），RNDIS / 兜底通道采用纯 Go FunctionFS + **`veth + AF_PACKET PACKET_MMAP`** 与 **16 深度 Linux AIO**。内置独立 Go DHCPv4 服务（`192.168.177.0/24`）和策略路由（`table 177` + TCPMSS），自动让电脑经手机当前 VPN 代理上网并无缝回退 Wi-Fi/蜂窝网络。
- **USB-C 主从角色控制、iPadOS 稳定与供电保护** — 内置 USB-C DRP 防翻转与自动恢复机制，支持手动切换 **USB 数据角色（自动 / 从设备 / 主机）** 与 **供电角色（受电 / 供电）**，一键切换充电、MTP、PTP、RNDIS 与 NCM，支持插线停充保护电池与下拉快捷磁贴。
- **约 1.8 MB 独立单文件 APK** — 无需刷入 KernelSU / Magisk 模块，无需重启。内置英文、简体中文、繁体中文、日文、韩文 5 种语言。

## 快速上手

**环境要求：** 已 Root 的 `arm64-v8a` 安卓设备（**Android 11–16**，支持 KernelSU / Magisk / APatch）。

1. 从 [Releases](https://github.com/AotianNeo/GhostPort/releases) 下载 `GhostPort.apk`。
2. 安装并打开 **GhostPort**，授予一次 Root 权限即可自动就绪。
3. 插上 USB 数据线连接电脑或 Mac，即可使用虚拟 Ventoy、文件夹映射、ISO 挂载或 USB 触控键鼠。

## 命令行用法

运行后可直接在 Termux 中使用 `ghostport` 命令：

```bash
# 查看当前状态
ghostport status

# 一键安装官方 Ventoy 核心并挂载 ISO 文件夹（可选 --rw 可写与 --ncm / --adb 组合）
ghostport ventoy install auto
ghostport ventoy mount /sdcard/GhostPort --rw --ncm

# 任意叠加或独立开关 NCM、RNDIS、ADB、MTP 与虚拟触控板
ghostport composite --ncm --adb --ptp
ghostport adb on | off

# 将任意文件夹映射为可读写虚拟 exFAT 或 FAT32 U 盘（去掉 --rw 则为只读）
ghostport mount-dir /sdcard/Download --exfat --rw
ghostport mount-dir /sdcard/GhostPort --fat32 --rw

# 直接挂载 ISO 或弹出全部虚拟驱动器
ghostport mount /sdcard/GhostPort/Win11.iso --fat32
ghostport unmount all

# 切换 USB 模式或开启虚拟触控板
ghostport mtp | rndis | ncm | charging
ghostport hid on --apple   # 或 --ptp / --mouse
```

## 从源码构建

无需 Gradle。准备好 **Go 1.22+**、**JDK 11+**、**Android SDK 命令行工具**（API 30+）与 `zip` 即可一键构建：

```bash
git clone https://github.com/AotianNeo/GhostPort.git
cd GhostPort
./build.sh
```

签名后的单文件 APK 输出在 `dist/GhostPort.apk`。

## 开源协议

基于 [MIT License](LICENSE) 开源。Copyright (c) 2026 AotianNeo.
