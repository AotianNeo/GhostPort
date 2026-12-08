<div align="center">

# GhostPort

**Root 化された Android 端末を、ゼロコピー仮想起動ドライブ・1000 Hz 高精度タッチパッド＆キーボード・総合 USB ガジェットコントローラに変える、約 1 MB の単一 APK。**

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
  <img src="https://img.shields.io/badge/engine-Go%20arm64%20FunctionFS-111827?style=flat-square" alt="Go arm64 FunctionFS" />
  <img src="https://img.shields.io/badge/build-Zero%20Gradle-111827?style=flat-square" alt="Gradle 不要ビルド" />
</p>

</div>

---

GhostPort は、従来の DriveDroid 構成や不安定な USB マスストレージスクリプト、外付け保守用ペリフェラルを置き換える、ネイティブ Android アプリ＋ユーザー空間 Go FunctionFS エンジンです。ISO イメージを一切展開せずにベアメタルサーバーや 15 年前のレガシー BIOS マシンを直接起動し、さらに同じ USB ケーブル 1 本で 1000 Hz 高精度タッチパッドと F1〜F12 対応ハードウェアキーボードを同時に操作できます。

KernelSU / Magisk モジュール不要、`sepolicy` パッチ不要、Gradle 不要。必要なのは約 1 MB の APK ファイル 1 つだけです。

## スクリーンショット

<div align="center">
<table>
  <tr>
    <td align="center" valign="top">
      <img src="docs/screenshots/ja_boot.png" width="260" alt="GhostPort 起動ドライブ画面 — ゼロコピー仮想 FAT32 と ISO マウント" />
      <br />
      <strong>起動ドライブ</strong>
      <br />
      <sub>ゼロコピー vFAT32 / DVD / HDD マルチ LUN マウント</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/ja_input.png" width="260" alt="GhostPort 入力画面 — 1000 Hz 高精度タッチパッドと F1〜F12 キーボード" />
      <br />
      <strong>入力</strong>
      <br />
      <sub>1000 Hz PTP / Apple Trackpad ＆ F1〜F12 キーボード</sub>
    </td>
    <td align="center" valign="top">
      <img src="docs/screenshots/ja_system.png" width="260" alt="GhostPort システム画面 — USB モード切替・充電一時停止・診断情報" />
      <br />
      <strong>システム</strong>
      <br />
      <sub>USB モード切替・充電一時停止・リアルタイム診断</sub>
    </td>
  </tr>
</table>
</div>

## 主な技術的特徴

### ゼロコピー仮想 FAT32 起動ドライブ

多くの Android 純正カーネルやレガシー BIOS は USB 光学ドライブエミュレーション（`CD-ROM` / 2048 バイトセクタ）との相性が悪く、ISO ファイルを物理 FAT32 パーティションへ展開する手間がかかりました。GhostPort はこの課題をユーザー空間で解決します。

- **Pure Go による UDF 1.02+ / ISO9660・Joliet リアルタイム合成**：FunctionFS ブロックエンジンが生の `.iso` ファイルを直接解析し、標準的な 512 バイトセクタの MBR + FAT32 USB-HDD としてメモリ上で動的に合成します。展開作業も追加ストレージ容量も一切不要です。
- **レガシー BIOS + UEFI 両対応ブート**：16 ビットリアルモード MBR と Windows `BOOTMGR` VBR、さらにネイティブ UEFI 起動パスを同時に構成し、Windows インストーラ・WinPE・各種 Linux Live イメージを安定して起動できます。
- **最大 8 LUN の柔軟な同時マウント**：仮想 FAT32（`fat32`）、光学ドライブ（`dvd`、2048 B セクタ）、生ディスクイメージ（`disk`、512 B セクタ、読取専用／読書き両対応）を最大 8 LUN まで同時マウント可能。端末上で `FAT32` / `exFAT` / `ext4` / `RAW` の空イメージ作成にも対応します。

### レガシー BIOS・旧世代ハードウェア向け堅牢化

実際のサーバー保守や現地リカバリでは、仕様に厳しい古いファームウェアへの対応が不可欠です。GhostPort の純粋ブートプロファイルは、レガシー EHCI コントローラおよび旧世代 BIOS 向けに徹底的にチューニングされています。

- **厳格な単一インターフェース純粋ブートモード**：Interface 0 のみを公開し、Microsoft `os_desc` ディスクリプタを除去した標準 BOT マスストレージ構成にすることで、複合デバイスを扱えない旧 BIOS でも確実に認識されます。
- **USB 2.0 High-Speed（`200 mA`）を標準採用**：旧マザーボードの過電流保護や SuperSpeed ネゴシエーション失敗を回避します。高速転送が必要な場合は設定から USB 3.x SuperSpeed へ切り替え可能です。
- **ゼロ STALL SCSI 準拠**：`TEST UNIT READY` への即時 GOOD 応答、ネイティブ `MODE SENSE Page 0x05` フレキシブルディスクジオメトリ応答、さらにホスト要求長に厳密に合わせたメタデータパディング（ゼロ STALL）を実装し、Dell OptiPlex 390（第 2 世代 Intel Core BIOS）などの旧世代機で発生する EHCI Data Toggle 同期ずれを解消しています。
- **8 MiB ゼロアロケーション非同期プリフェッチキャッシュ**：USB 2.0 High-Speed のバルク転送帯域を余すことなく引き出します。
- **`GODEBUG=asyncpreemptoff=1` 実行**：Go ランタイムの非同期プリエンプション用 `SIGURG` シグナルによる Linux FunctionFS ブロッキング I/O の `EINTR` 中断を防ぎ、USB パケット異常終了を根絶します。

### 超高ポーリング高精度タッチパッド＆ハードウェアキーボード

GhostPort はスマートフォンのタッチ画面を低遅延 USB HID コンソールへと変えます。単体 HID モードに加え、仮想起動ドライブと 1 本のケーブル上で共存するコンポジットモードにも対応します。

- **Windows 高精度タッチパッド（PTP）**：ネイティブ 5 本指マルチタッチ HID コレクション（`Usage Page 0x0D` / `Usage 0x05`）、256 バイト Microsoft THQA 認証 Feature Blob、ClickPad 機能・選択的レポート制御、マウスフォールバックコレクションを備え、**1000 Hz** USB ポーリング（HS `bInterval=4` / FS `bInterval=1`）で動作します。
- **Apple Magic Trackpad 2 モード**：`0x05AC:0x0265` として動作し、macOS ネイティブのマルチタッチ有効化シーケンスと 1000 Hz ポーリングに対応します。
- **汎用ブートマウス＆BIOS キーボード**：プリブート環境でも安全に動作するブートプロトコルキーボード＆3 ボタンホイールマウス。`no_out_endpoint=1` を有効化することで、BIOS・UEFI・macOS 環境での LED 出力レポートによるブロックを防止します。
- **アンバッファードタッチ入力パイプライン**：Android の `requestUnbufferedDispatch` と `MotionEvent` 履歴バッチ取得により、ゲーミング端末本来のデジタイザ走査レート（**240 Hz 〜 1000 Hz**）を解放。永続的な `TCP_NODELAY` バイナリストリーム経由でエンジンへ直送します（`127.0.0.1:22293`：36 バイト固定リトルエンディアン 5 指フレーム、`127.0.0.1:22292`：4 バイトマウス高速パス）。
- **フル機能ワークステーションキーボード**：**F1〜F12** ファンクションキー列、BIOS・ナビゲーションショートカット（`Esc`、`Del`、`Tab`、`Ctrl+Alt+Del`）、スティッキー修飾キー（`Ctrl`、`Alt`、`Shift`、`Win/⌘`）、文字列ダイレクト入力に対応します。

### 約 1 MB の単一独立 APK（モジュール不要・Gradle 不要）

- **自己ブートストラップ構成**：静的リンクされた `linux/arm64` Go エンジン（`assets/ghostport-engine`）と特権デーモン DEX（`assets/ghostport-ctl.dex`）を 1 つの APK に内包。初回に Root 権限を許可するだけで `/data/adb/ghostport` へ自動展開・起動し、KernelSU/Magisk モジュールの導入や再起動は一切不要です。
- **Android 16 / HyperOS 3 の 5 階層 cgroup フリーズ回避**：独立スーパーバイザが `ghostport_ctl` と `ghostport-engine` をアプリの cgroup から 5 階層すべて切り離し（`0::/`、`blkio:/`、`top-app`、`oom_score_adj=-1000`）、強力なバックグラウンド凍結を回避します。`BOOT_COMPLETED` 自動起動および `system_server` `linkToDeath` 監視による自動復旧も実装しています。
- **統合 USB コントローラ**：`充電のみ`、`MTP`、`PTP`、`RNDIS`、macOS ドライバ不要の `NCM` ネットワークの即時切替、長時間接続時の充電一時停止（バッテリー保護）、クイック設定タイル、Termux CLI（`ghostport`）、5 言語 UI（英語・簡体字中国語・繁体字中国語・日本語・韓国語）を標準搭載しています。

## 実機ベンチマーク

実機環境（USB 2.0 High-Speed 接続）において、**3.54 GiB / 全 42 ファイルの Windows Server 2022 ISO** を端から端まで連続読み込みした計測結果です。

| 計測項目 | GhostPort Go FunctionFS（`vFAT32`） | Linux カーネル `f_mass_storage` |
| :--- | :--- | :--- |
| 連続読み込みスループット | **36.76 MB/s**（+5.4%） | 34.87 MB/s |
| USB バスリセット / EHCI STALL 同期ずれ | **0 回** | 0 回 |
| 全 42 ファイル整合性検証 | **100% ビット単位 SHA-256 完全一致** | 100% ビット単位 SHA-256 完全一致 |
| ISO 展開用の追加ストレージ消費 | **0 B**（ゼロコピー動的合成） | 展開済み FAT32 イメージが必要 |
| 旧世代 BIOS 実機起動（Dell OptiPlex 390） | **検証済み**（MBR + `BOOTMGR` VBR / UEFI） | 光学／HDD 互換性に依存 |

## アーキテクチャ

```text
+-------------------------------------------------------------------------+
|                    Android ネイティブアプリ (io.ghostport.app)           |
|     UI (起動ドライブ / 入力 / システム) · アンバッファードタッチ · QS タイル |
|     同梱アセット: ghostport-engine (arm64) + ghostport-ctl.dex           |
+---------------------+---------------------------------+-----------------+
                      |                                 |
    HTTP/JSON-RPC (127.0.0.1:22291)        TCP_NODELAY バイナリストリーム
    認証ヘッダ: X-GhostPort-Token           :22292 (4B マウス) / :22293 (36B 5本指)
                      |                                 |
                      v                                 v
+-------------------------------------+ +---------------------------------+
|   特権デーモン (root)                | |   Go FunctionFS エンジン (arm64) |
|   ghostport_ctl (app_process)       | |   ghostport-engine              |
|   - ConfigFS / USB HAL 制御          | |   GODEBUG=asyncpreemptoff=1     |
|   - 5 階層 cgroup フリーズ回避       | |   1. ストレージ (--ffs ghostport)|
|   - ブートマウス＆HID キーボード     | |      UDF/ISO9660 -> vFAT32      |
|   - USB モード (MTP/PTP/RNDIS/NCM)  | |      8 MiB 非同期プリフェッチ    |
|   - 充電一時停止・自己修復           | |   2. HID (--hid-mode ptp|apple) |
|   - Termux CLI (`ghostport`)        | |      Win PTP / Apple Trackpad 2 |
+------------------+------------------+ +----------------+----------------+
                   |                                     |
                   | ConfigFS (/config/usb_gadget/g1)    | FunctionFS
                   | ffs.ghostport / ffs.gphid / hidg    | /dev/usb-ffs/*
                   v                                     v
+-------------------------------------------------------------------------+
|               Linux USB Gadget サブシステム (DWC3 / UDC)                 |
+------------------------------------+------------------------------------+
                                     |
                                USB ケーブル
                                     v
           レガシー BIOS · UEFI · Windows · macOS · Linux ホスト
```

## 動作要件とインストール

### 動作要件

- **Android 11〜16**（API 30 以上）を搭載し、KernelSU・Magisk・APatch のいずれかで Root 化された `arm64-v8a` 端末。
- Linux USB Gadget ConfigFS および FunctionFS を有効化したカーネル（近年の Qualcomm・MediaTek・GKI カーネルでは標準対応）。

### インストール手順

1. [Releases](https://github.com/AotianNeo/GhostPort/releases) から `GhostPort.apk` をダウンロードします（または下記手順でソースからビルドします）。
2. APK をインストールし、**GhostPort** を起動します。
3. Root 権限の許可ダイアログを承認します。内蔵 Go エンジンと制御用 DEX が `/data/adb/ghostport` へ自動展開され、cgroup フリーズ回避とバックグラウンド起動が即座に完了します（フラッシュや再起動は不要です）。

## ソースからのビルド（Gradle 不要）

GhostPort は Gradle や重い IDE 依存を排除しています。標準的な CLI ツールのみで、Go エンジン・特権デーモン DEX・Android リソース・署名済み APK まで数秒でビルドできます。

### 必要なツール

- **Go 1.22 以上**（`go`）
- **JDK 11 以上**（`javac`、`keytool`）
- **Android SDK Command-Line Tools**（`aapt2`、`d8`、`zipalign`、`apksigner`、および `platforms/android-36/android.jar` または API 30 以上）
- `zip`

### ビルド手順

```bash
git clone https://github.com/AotianNeo/GhostPort.git
cd GhostPort
./build.sh
```

成果物は `dist/` に生成されます。

- `dist/GhostPort.apk` — 自己完結型の署名済み APK（約 1 MB）
- `dist/ghostport-engine` — 単体 `linux/arm64` Go エンジンバイナリ
- `dist/ghostport-ctl.dex` — 単体デーモン＆CLI DEX

署名用キーストアが存在しない場合、`./build.sh` はローカル開発用キーストア（`ghostport-dev.keystore`、Git 無視対象）を自動生成します。リリース署名を行う場合は環境変数で指定してください。

```bash
GHOSTPORT_KEYSTORE=/path/to/release.keystore \
GHOSTPORT_KEY_ALIAS=release \
GHOSTPORT_STORE_PASS=... \
GHOSTPORT_KEY_PASS=... \
./build.sh
```

### Termux SSH 経由での実機デプロイ

```bash
./deploy.sh 192.168.1.138
```

`deploy.sh` は SSH（既定ホスト `192.168.1.138`、ポート `8022`、`GHOSTPORT_SSH_PORT` と `GHOSTPORT_SSH_KEY` で変更可能）経由で `dist/GhostPort.apk` を転送し、旧 `fixdd` / `usbdeck` / `ghostport` デーモンを停止したうえで `pm install -r -g` によりインストール、`io.ghostport.app/.MainActivity` を起動します。

## CLI とローカル API

デーモン起動後、Termux 環境に `/data/data/com.termux/files/usr/bin/ghostport` ラッパー（互換エイリアス `usb-mode` 付き）が自動配置されます。

```bash
# USB ガジェット・LUN・HID・電源の状態を確認
ghostport status --json

# ISO をゼロコピー仮想 FAT32 起動ドライブとしてマウント（純粋単一インターフェース）
ghostport mount /sdcard/Download/WinServer2022.iso --lun 0 --fat32 --pure

# 読み書き可能な生ディスクイメージを追加マウント
ghostport mount /sdcard/GhostPort/tools.img --lun 1 --disk --rw --pure

# 指定 LUN または全 LUN をアンマウント
ghostport unmount 0
ghostport unmount all

# フォーマット済みの空ディスクイメージを作成
ghostport mkimg tools.img 256 fat32 GHOSTPORT

# USB モード切替・充電一時停止の制御
ghostport charging | mtp | ptp | rndis | ncm | heal
ghostport charge off | on | status

# シェルから HID 入力を制御
ghostport hid on --composite
ghostport hid key ctrl+alt+del
ghostport hid type "ip a\n"
```

### ループバック API 概要

| エンドポイント / ポート | プロトコル | 用途 |
| :--- | :--- | :--- |
| `127.0.0.1:22291` | HTTP / JSON-RPC（`X-GhostPort-Token`） | ステータス取得、マウント／アンマウント、USB モード切替、HID 制御、イメージ管理、充電制御、診断情報 |
| `127.0.0.1:22292` | `TCP_NODELAY` バイナリ（`<token>\n` -> `OK\n`） | 4 バイト汎用ブートマウスフレーム（`buttons, dx, dy, wheel`） |
| `127.0.0.1:22293` | `TCP_NODELAY` バイナリ（`<token>\n` -> `OK\n`） | 36 バイト LE 5 本指 PTP / Apple Magic Trackpad 2 フレーム |

## リポジトリ構成

```text
GhostPort/
├── engine/      # Pure Go linux/arm64 FunctionFS ストレージ (vFAT32/DVD/HDD) ＆ HID (PTP/Apple) エンジン
├── daemon/      # Android Root ConfigFS/HAL コントローラ・RPC サーバ・CLI (ghostport-ctl.dex)
├── app/         # 依存ゼロのネイティブ Android UI・アンバッファードタッチパッド・QS タイル・5 言語リソース
├── stubs/       # コンパイル時専用の Android 非公開 API スタブ
├── docs/        # ドキュメント素材とスクリーンショット
├── build.sh     # Gradle 不要ビルドスクリプト -> dist/GhostPort.apk
├── deploy.sh    # Termux SSH デプロイスクリプト
└── LICENSE      # MIT ライセンス
```

## ライセンス

GhostPort は [MIT License](LICENSE) の下で公開されています。Copyright (c) 2026 AotianNeo.
