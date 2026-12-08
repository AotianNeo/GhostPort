<div align="center">

# GhostPort

**用一个约 1 MB 的独立 APK，将已 Root 的安卓手机变成零拷贝虚拟 FAT32 启动盘、1000 Hz 精密触控板与硬件键盘，以及全模式 USB 控制台。**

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
  <img src="https://img.shields.io/badge/engine-Go%20arm64%20FunctionFS-111827?style=flat-square" alt="Go arm64 FunctionFS 引擎" />
  <img src="https://img.shields.io/badge/build-Zero%20Gradle-111827?style=flat-square" alt="零 Gradle 构建" />
</p>

</div>

---

GhostPort 以原生 Android 应用搭配用户态 Go FunctionFS 引擎，彻底替代陈旧的 DriveDroid 方案、不稳定的挂载脚本与繁琐的运维外设。无需解压 ISO，即可直接引导裸机服务器或十多年前的老旧 BIOS 主机；通过同一根 USB 数据线，还能同步提供 1000 Hz 精密触控板与完整 F1–F12 硬件键盘。

无需 KernelSU 或 Magisk 模块，无需 `sepolicy` 补丁，无需 Gradle —— 仅一个约 1 MB 的单文件 APK。

## 界面预览

<div align="center">
<table>
  <tr>
    <td align="center" valign="top">
      <img src="docs/screenshots/zh_boot.png" width="260" alt="GhostPort 启动盘页面 —— 零拷贝虚拟 FAT32 与多 LUN 挂载" />
      <br />
      <strong>启动盘</strong>
      <br />
      <sub>零拷贝虚拟 FAT32 / 光驱 / 硬盘多 LUN 挂载</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/zh_input.png" width="260" alt="GhostPort 触控键鼠页面 —— 1000 Hz 精密触控板与 F1-F12 键盘" />
      <br />
      <strong>触控键鼠</strong>
      <br />
      <sub>1000 Hz 精密触控板 / 苹果触控板与 F1–F12 键盘</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/zh_system.png" width="260" alt="GhostPort 更多页面 —— USB 模式切换、停充控制与诊断信息" />
      <br />
      <strong>更多</strong>
      <br />
      <sub>全模式 USB 切换、电池停充保护与实时诊断</sub>
    </td>
  </tr>
</table>
</div>

## 核心工程特性

### 零拷贝虚拟 FAT32 启动盘

大多数手机原厂内核与老旧 BIOS 对 USB 光驱模拟（`CD-ROM` / 2048 字节扇区）兼容性极差，往往迫使用户将 ISO 手动解压到实体 FAT32 分区。GhostPort 在用户态彻底解决了这一痛点：

- **纯 Go 实时合成 UDF 1.02+ 与 ISO9660/Joliet**：用户态 FunctionFS 块引擎直接解析原始 `.iso` 文件，在内存中实时合成为标准 512 字节扇区的 MBR + FAT32 USB 硬盘，零解压、零额外存储占用。
- **传统 BIOS + UEFI 双模引导**：同步合成 16 位实模式 MBR、Windows `BOOTMGR` VBR 以及标准 UEFI 引导路径，轻松引导 Windows 安装镜像、WinPE 与各类 Linux Live 系统。
- **最多 8 LUN 灵活混挂**：支持虚拟 FAT32（`fat32`）、虚拟光驱（`dvd`，2048 字节扇区）与原始磁盘镜像（`disk`，512 字节扇区，支持只读或读写）多 LUN 并发挂载，并内置手机端空白镜像创建与格式化（`FAT32`、`exFAT`、`ext4`、`RAW`）。

### 老旧 BIOS 与古董硬件深度加固

真实的现场装机与服务器抢修往往面对苛刻的固件栈。GhostPort 的纯启动盘模式针对传统 EHCI 控制器与老旧 BIOS 做了专项加固：

- **严格单接口纯启动模式**：仅暴露 Interface 0，彻底清除 Microsoft `os_desc` 描述符并采用标准 BOT 大容量存储配置，避免老固件在解析复合描述符时卡死或忽略设备。
- **默认 USB 2.0 High-Speed（`200 mA`）**：规避老旧主板前置 USB 口的过流保护与 SuperSpeed 握手异常，需要更高带宽时可按需切换至 USB 3.x。
- **零 STALL SCSI 协议兼容**：立即返回 `TEST UNIT READY` 就绪状态，原生实现 `MODE SENSE Page 0x05` 可移动软盘几何参数，并对所有元数据响应按主机请求长度精确补齐、零 STALL —— 彻底消除 Dell OptiPlex 390（Intel 二代酷睿 BIOS）等老主板的 EHCI Data Toggle 失步问题。
- **8 MiB 零分配异步预读缓存**：持续打满 USB 2.0 批量传输带宽，顺滑应对连续读取。
- **启用 `GODEBUG=asyncpreemptoff=1`**：禁止 Go 运行时的异步抢占信号 `SIGURG` 打断 Linux FunctionFS 阻塞读写（避免触发 `EINTR` 导致 USB 数据包异常中止）。

### 超高回报率精密触控板与硬件键盘

GhostPort 可将手机屏幕变为低延迟 USB HID 输入终端，既支持独立键鼠模式，也支持与虚拟启动盘复合共存（一线搞定装机与操作）：

- **Windows 精密触控板（PTP）**：原生 5 指多点触控描述符（`Usage Page 0x0D`、`Usage 0x05`），内置 256 字节微软 THQA 硬件认证 Feature Blob、ClickPad 能力声明与选择性上报控制，附带鼠标回退集合，支持 **1000 Hz** USB 轮询（HS `bInterval=4` / FS `bInterval=1`）。
- **Apple 妙控板 2 模式**：模拟 `0x05AC:0x0265` USB 设备，完整响应 macOS 原生多点触控激活请求并运行于 1000 Hz 轮询率。
- **通用引导鼠标与 BIOS 键盘**：符合预启动引导协议的硬件键盘与三键滚轮鼠标，启用 `no_out_endpoint=1` 防止 BIOS、UEFI 及 macOS 因 LED 输出报告阻塞。
- **无缓冲触控采样管线**：利用 Android `requestUnbufferedDispatch` 与历史触控批处理采样，释放电竞手机完整触控报点率（**240 Hz – 1000 Hz**），通过持久化 `TCP_NODELAY` 二进制流直传引擎（`127.0.0.1:22293` 定长 36 字节小端 5 指帧；`127.0.0.1:22292` 4 字节鼠标快路径）。
- **完整运维键盘布局**：配备完整 **F1–F12** 功能键、常用 BIOS 与导航快捷键（`Esc`、`Del`、`Tab`、`Ctrl+Alt+Del`）、粘滞修饰键（`Ctrl`、`Alt`、`Shift`、`Win/⌘`）以及整段文本直输。

### 约 1 MB 单文件独立 APK（零模块、零 Gradle）

- **内置引擎自举**：静态编译的 `linux/arm64` Go 引擎（`assets/ghostport-engine`）与特权控制面 DEX（`assets/ghostport-ctl.dex`）全部打包于约 1 MB 的单个 APK 内。首次授予 Root 权限后自动部署至 `/data/adb/ghostport`，无需刷入任何 KernelSU/Magisk 模块，也无需重启手机。
- **Android 16 / HyperOS 3 五层 cgroup 墓碑逃逸**：独立守护进程在启动时自动迁出应用分组并横跨 5 个 cgroup 层级（`0::/`、`blkio:/`、`top-app`、`oom_score_adj=-1000`），彻底抵御系统冻结杀后台；同时支持开机自启（`BOOT_COMPLETED`）与 `system_server` `linkToDeath` 异常自愈。
- **全功能 USB 控制台**：支持 `仅充电`、`MTP`、`PTP`、`RNDIS` 与 macOS 免驱 `NCM` 网卡一键切换，支持硬件停充保护电池、下拉快捷磁贴、Termux 命令行工具（`ghostport`）以及 5 种内置界面语言（英文、简体中文、繁体中文、日文、韩文）。

## 实机基准测试

测试负载：在真实硬件的 USB 2.0 High-Speed 链路上完整顺序读取 **3.54 GiB / 42 个文件的 Windows Server 2022 ISO**：

| 测试指标 | GhostPort Go FunctionFS（`vFAT32`） | Linux 内核 `f_mass_storage` |
| :--- | :--- | :--- |
| 持续读取吞吐量 | **36.76 MB/s**（+5.4%） | 34.87 MB/s |
| USB 总线复位 / EHCI STALL 失步 | **0 次** | 0 次 |
| 全部 42 个文件数据校验 | **100% 逐位 SHA-256 一致** | 100% 逐位 SHA-256 一致 |
| ISO 解压额外空间开销 | **0 B**（内存零拷贝实时合成） | 需提前解压或转换镜像 |
| 老旧 BIOS 实机引导（Dell OptiPlex 390） | **实测通过**（MBR + `BOOTMGR` VBR 与 UEFI） | 视内核光驱/磁盘模拟兼容性而定 |

## 系统架构

```text
+-------------------------------------------------------------------------+
|                     Android 原生客户端 (io.ghostport.app)                |
|      三页签界面 (启动盘 / 触控键鼠 / 更多) · 无缓冲触控 · 下拉快捷磁贴     |
|      内置资产: ghostport-engine (arm64) + ghostport-ctl.dex             |
+---------------------+---------------------------------+-----------------+
                      |                                 |
    本机 HTTP/JSON-RPC (127.0.0.1:22291)     TCP_NODELAY 持久化二进制流
    鉴权头: X-GhostPort-Token                :22292 (4B 鼠标) / :22293 (36B 五指)
                      |                                 |
                      v                                 v
+-------------------------------------+ +---------------------------------+
|   特权守护进程 (root)                | |   Go FunctionFS 引擎 (arm64)   |
|   ghostport_ctl (app_process)       | |   ghostport-engine              |
|   - ConfigFS 与 USB HAL 调度         | |   GODEBUG=asyncpreemptoff=1     |
|   - 5 层 cgroup 墓碑逃逸与看门狗     | |   1. 虚拟存储 (--ffs ghostport)  |
|   - 引导鼠标与 HID 硬件键盘          | |      UDF/ISO9660 -> vFAT32      |
|   - USB 模式 (MTP/PTP/RNDIS/NCM)    | |      8 MiB 零分配异步预读缓存     |
|   - 停充保护与一键自愈               | |   2. 精密 HID (--hid-mode ...)   |
|   - Termux CLI (`ghostport`)        | |      Win PTP / Apple Trackpad 2 |
+------------------+------------------+ +----------------+----------------+
                   |                                     |
                   | ConfigFS (/config/usb_gadget/g1)    | FunctionFS
                   | ffs.ghostport / ffs.gphid / hidg    | /dev/usb-ffs/*
                   v                                     v
+-------------------------------------------------------------------------+
|                  Linux USB Gadget 子系统 (DWC3 / UDC)                    |
+------------------------------------+------------------------------------+
                                     |
                                 USB 数据线
                                     v
             传统 BIOS · UEFI · Windows · macOS · Linux 主机
```

## 环境要求与安装

### 环境要求

- 已获取 Root 权限的 `arm64-v8a` 安卓设备，系统为 **Android 11–16**（API 30+），支持 KernelSU、Magisk 或 APatch。
- 内核启用 Linux USB Gadget ConfigFS 与 FunctionFS（主流高通、联发科与 GKI 内核默认支持）。

### 安装步骤

1. 从 [Releases](https://github.com/AotianNeo/GhostPort/releases) 下载 `GhostPort.apk`（或按下方说明从源码构建）。
2. 直接安装 APK 并打开 **GhostPort**。
3. 在弹出的 Root 授权框中点击允许。应用会自动将内置的 Go 引擎与守护进程 DEX 释放至 `/data/adb/ghostport`、完成 cgroup 逃逸并拉起后台服务，全程无需刷机或重启。

## 从源码构建（零 Gradle）

GhostPort 刻意摒弃 Gradle 与臃肿的 IDE 依赖，使用标准命令行工具即可在数秒内完成 Go 引擎交叉编译、守护进程 DEX 编译、资源打包与 APK 签名。

### 构建依赖

- **Go 1.22+**（`go`）
- **JDK 11+**（`javac`、`keytool`）
- **Android SDK 命令行工具**（`aapt2`、`d8`、`zipalign`、`apksigner` 以及 `platforms/android-36/android.jar` 或 API 30+）
- `zip`

### 一键编译

```bash
git clone https://github.com/AotianNeo/GhostPort.git
cd GhostPort
./build.sh
```

编译产物输出至 `dist/` 目录：

- `dist/GhostPort.apk` —— 完整自包含签名 APK（约 1 MB）
- `dist/ghostport-engine` —— 独立 `linux/arm64` Go 引擎二进制
- `dist/ghostport-ctl.dex` —— 独立守护进程与 CLI DEX

若本地不存在签名密钥，`./build.sh` 会自动生成开发用 keystore（`ghostport-dev.keystore`，已被 `.gitignore` 忽略）。正式发布签名可通过环境变量指定：

```bash
GHOSTPORT_KEYSTORE=/path/to/release.keystore \
GHOSTPORT_KEY_ALIAS=release \
GHOSTPORT_STORE_PASS=... \
GHOSTPORT_KEY_PASS=... \
./build.sh
```

### 通过 Termux SSH 部署到手机

```bash
./deploy.sh 192.168.1.138
```

`deploy.sh` 会经由 SSH（默认地址 `192.168.1.138`、端口 `8022`，可通过 `GHOSTPORT_SSH_PORT` 与 `GHOSTPORT_SSH_KEY` 覆盖）上传 `dist/GhostPort.apk`，清理任何旧版 `fixdd` / `usbdeck` / `ghostport` 残留守护进程，调用 `pm install -r -g` 完成安装并启动 `io.ghostport.app/.MainActivity`。

## 命令行与本机 API

服务启动后会自动在 Termux 中安装 `/data/data/com.termux/files/usr/bin/ghostport` 命令行封装（同时保留 `usb-mode` 兼容别名）：

```bash
# 查看当前 USB Gadget、LUN、HID 与供电状态
ghostport status --json

# 以纯启动盘零拷贝虚拟 FAT32 模式挂载 ISO
ghostport mount /sdcard/Download/WinServer2022.iso --lun 0 --fat32 --pure

# 追加挂载可读写原始磁盘镜像
ghostport mount /sdcard/GhostPort/tools.img --lun 1 --disk --rw --pure

# 卸载指定 LUN 或全部卸载
ghostport unmount 0
ghostport unmount all

# 创建并格式化空白磁盘镜像
ghostport mkimg tools.img 256 fat32 GHOSTPORT

# 切换 USB 模式或控制停充保护
ghostport charging | mtp | ptp | rndis | ncm | heal
ghostport charge off | on | status

# 命令行控制 HID 键鼠输入
ghostport hid on --composite
ghostport hid key ctrl+alt+del
ghostport hid type "ip a\n"
```

### 本机回环接口一览

| 地址 / 端口 | 协议 | 用途 |
| :--- | :--- | :--- |
| `127.0.0.1:22291` | HTTP / JSON-RPC（`X-GhostPort-Token`） | 状态查询、镜像挂载卸载、USB 模式切换、HID 控制、镜像管理、停充控制与诊断 |
| `127.0.0.1:22292` | `TCP_NODELAY` 二进制流（`<token>\n` -> `OK\n`） | 4 字节通用引导鼠标帧（`buttons, dx, dy, wheel`） |
| `127.0.0.1:22293` | `TCP_NODELAY` 二进制流（`<token>\n` -> `OK\n`） | 36 字节小端 5 指 PTP / Apple 妙控板 2 帧 |

## 仓库目录结构

```text
GhostPort/
├── engine/      # 纯 Go linux/arm64 FunctionFS 虚拟存储 (vFAT32/DVD/HDD) 与 HID (PTP/Apple) 引擎
├── daemon/      # Android Root ConfigFS/HAL 控制器、RPC 服务端与 CLI (ghostport-ctl.dex)
├── app/         # 零依赖原生 Android UI、无缓冲触控板、下拉快捷磁贴与 5 国语言资源
├── stubs/       # 仅用于编译期的 Android 隐藏 API 存根
├── docs/        # 文档素材与界面截图
├── build.sh     # 零 Gradle 一键构建脚本 -> dist/GhostPort.apk
├── deploy.sh    # Termux SSH 一键部署脚本
└── LICENSE      # MIT 开源协议
```

## 开源协议

GhostPort 基于 [MIT License](LICENSE) 开源发布。Copyright (c) 2026 AotianNeo.
