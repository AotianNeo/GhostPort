<div align="center">

# GhostPort

**約 1.5 MB の単一 APK で、Root 化 Android 端末を仮想 Ventoy 起動ドライブ、ゼロコピー仮想 exFAT/FAT32 USB ディスク、1000 Hz Windows/Mac トラックパッド＆フルキーボードに変えるツール。**

<p>
  <a href="README.md">English</a> ·
  <a href="README.zh-CN.md">简体中文</a> ·
  <strong>日本語</strong>
</p>

<p>
  <a href="https://github.com/AotianNeo/GhostPort/actions/workflows/ci.yml"><img src="https://github.com/AotianNeo/GhostPort/actions/workflows/ci.yml/badge.svg" alt="CI ステータス" /></a>
  <a href="https://github.com/AotianNeo/GhostPort/releases/latest"><img src="https://img.shields.io/github/v/release/AotianNeo/GhostPort?style=flat-square&color=111827" alt="最新リリース" /></a>
  <img src="https://img.shields.io/badge/license-MIT-111827?style=flat-square" alt="MIT ライセンス" />
  <img src="https://img.shields.io/badge/android-11%E2%80%9316%20(Root)-111827?style=flat-square" alt="Android 11〜16 Root" />
</p>

</div>

---

## スクリーンショット

<div align="center">
<table>
  <tr>
    <td align="center" valign="top">
      <img src="docs/screenshots/ja_boot.png" width="260" alt="GhostPort 起動ドライブ画面 — 仮想 Ventoy・フォルダ仮想化・ISO マウント" />
      <br />
      <strong>起動ドライブ</strong>
      <br />
      <sub>仮想 Ventoy・フォルダ仮想化・ISO マウント</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/ja_input.png" width="260" alt="GhostPort 入力画面 — 1000 Hz トラックパッドと F1〜F12 キーボード" />
      <br />
      <strong>入力</strong>
      <br />
      <sub>Windows / Apple トラックパッド＆F1〜F12 キーボード</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/ja_system.png" width="260" alt="GhostPort システム画面 — USB モード切替と充電制御" />
      <br />
      <strong>システム</strong>
      <br />
      <sub>USB モード・充電一時停止・言語設定</sub>
    </td>
  </tr>
</table>
</div>

## 主な機能

- **仮想 Ventoy モード（読み取り専用 / 読み書き対応）** — ISO フォルダを指定するだけで、PC 起動時の Ventoy メニューから直接 OS を選択可能。展開もコピーも不要で 4 GB 超の ISO・UEFI / BIOS に対応し、オプションの**読み書きモード**で PC から直接 ISO 追加や `ventoy.json` 編集もできます。
- **マルチモード USB 複合マトリクス** — 1 本のケーブルで **Ventoy + NCM + ADB** や **exFAT 読み書き + ADB + トラックパッド** など複数機能を同時有効化。NCM・RNDIS・ADB・MTP・高精度タッチパッドを仮想ドライブを保ったまま個別に ON/OFF できます。
- **任意フォルダの仮想 USB ドライブ化（読み書き対応）** — 端末内の任意フォルダをゼロコピーで **exFAT**（4 GB 超対応）または **FAT32** の仮想 USB メモリとして公開。PC からの書き込みをフォルダへ自動反映でき、Windows・macOS Finder・Linux・BIOS・UEFI でそのまま認識されます。
- **ゼロコピー ISO＆マルチ LUN マウント** — Windows・Linux・WinPE の生 ISO を仮想 FAT32・DVD-ROM・生ディスクとして最大 8 LUN までマウント可能。端末上で空イメージの作成もできます。
- **1000 Hz Windows / Mac トラックパッド＆フルキーボード** — **Windows 高精度タッチパッド**、**Apple Magic Trackpad 2**（macOS ジェスチャ・慣性スクロール対応）、汎用 BIOS マウスに加え、スティッキー修飾キー付きの **F1〜F12** キーボードを備えます。
- **USB モード＆充電制御** — 充電のみ・MTP・PTP・RNDIS・macOS ドライバ不要の NCM をワンタップ切替。長時間接続時の充電一時停止やクイック設定タイルにも対応します。
- **約 1.5 MB の単一 APK** — KernelSU / Magisk モジュール不要、再起動不要。英語・簡体字中国語・繁体字中国語・日本語・韓国語の 5 言語に対応。

## クイックスタート

**動作要件：** KernelSU / Magisk / APatch で Root 化された **Android 11〜16**（`arm64-v8a`）端末。

1. [Releases](https://github.com/AotianNeo/GhostPort/releases) から `GhostPort.apk` をダウンロードします。
2. APK をインストールして **GhostPort** を開き、初回のみ Root 権限を許可します。
3. USB ケーブルで PC や Mac に接続すれば、仮想 Ventoy・フォルダ仮想化・ISO 起動・トラックパッドをすぐに利用できます。

## CLI での利用

Termux から `ghostport` コマンドで直接操作できます：

```bash
# 現在の状態を確認
ghostport status

# 公式 Ventoy コアを導入し ISO フォルダを起動（--rw / --ncm / --adb の同時指定可）
ghostport ventoy install auto
ghostport ventoy mount /sdcard/GhostPort --rw --ncm

# NCM・RNDIS・ADB・MTP・HID を稼働中のモードへ動的に組み合わせ
ghostport composite --ncm --adb --ptp
ghostport adb on | off

# 任意フォルダを読み書き可能な仮想 exFAT または FAT32 ドライブとしてマウント
ghostport mount-dir /sdcard/Download --exfat --rw
ghostport mount-dir /sdcard/GhostPort --fat32 --rw

# ISO を直接マウント / 全ドライブを取り出し
ghostport mount /sdcard/GhostPort/Win11.iso --fat32
ghostport unmount all

# USB モード切替 / 仮想トラックパッド有効化
ghostport mtp | rndis | ncm | charging
ghostport hid on --apple   # または --ptp / --mouse
```

## ソースからビルド

Gradle 不要。**Go 1.22+**、**JDK 11+**、**Android SDK Command-Line Tools**（API 30+）、`zip` があればビルドできます：

```bash
git clone https://github.com/AotianNeo/GhostPort.git
cd GhostPort
./build.sh
```

署名済み APK は `dist/GhostPort.apk` に出力されます。

## ライセンス

MIT License — Copyright (c) 2026 AotianNeo. 詳細は [LICENSE](LICENSE) をご覧ください。
