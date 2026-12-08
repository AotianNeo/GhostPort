#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")" && pwd)"
DIST_DIR="$ROOT_DIR/dist"
KEYSTORE="${GHOSTPORT_KEYSTORE:-$ROOT_DIR/ghostport-dev.keystore}"
KEY_ALIAS="${GHOSTPORT_KEY_ALIAS:-ghostport}"
STORE_PASS="${GHOSTPORT_STORE_PASS:-ghostport-dev-key}"
KEY_PASS="${GHOSTPORT_KEY_PASS:-$STORE_PASS}"

for cmd in go javac keytool zip; do
  if ! command -v "$cmd" >/dev/null 2>&1; then
    echo "error: required tool '$cmd' not found in PATH" >&2
    exit 1
  fi
done

SDK_ROOT="${ANDROID_SDK_ROOT:-${ANDROID_HOME:-}}"
if [[ -z "$SDK_ROOT" ]]; then
  for cand in \
    /opt/homebrew/share/android-commandlinetools \
    "$HOME/Library/Android/sdk" \
    /usr/local/share/android-commandlinetools \
    "$HOME/Android/Sdk" \
    /usr/lib/android-sdk; do
    if [[ -d "$cand" ]]; then
      SDK_ROOT="$cand"
      break
    fi
  done
fi

if [[ -z "$SDK_ROOT" || ! -d "$SDK_ROOT" ]]; then
  echo "error: Android SDK not found; set ANDROID_SDK_ROOT or ANDROID_HOME" >&2
  exit 1
fi

if [[ -z "${BUILD_TOOLS:-}" ]]; then
  BUILD_TOOLS="$(ls -d "$SDK_ROOT"/build-tools/36.* 2>/dev/null | sort -V | tail -n 1 || true)"
  if [[ -z "$BUILD_TOOLS" ]]; then
    BUILD_TOOLS="$(ls -d "$SDK_ROOT"/build-tools/* 2>/dev/null | sort -V | tail -n 1 || true)"
  fi
fi

if [[ -z "$BUILD_TOOLS" || ! -x "$BUILD_TOOLS/aapt2" ]]; then
  echo "error: Android SDK build-tools (aapt2, d8, zipalign, apksigner) not found under $SDK_ROOT/build-tools" >&2
  exit 1
fi

if [[ -z "${ANDROID_JAR:-}" ]]; then
  ANDROID_JAR="$SDK_ROOT/platforms/android-36/android.jar"
  if [[ ! -f "$ANDROID_JAR" ]]; then
    ANDROID_JAR="$(ls "$SDK_ROOT"/platforms/android-*/android.jar 2>/dev/null | sort -V | tail -n 1 || true)"
  fi
fi

if [[ -z "$ANDROID_JAR" || ! -f "$ANDROID_JAR" ]]; then
  echo "error: android.jar not found under $SDK_ROOT/platforms" >&2
  exit 1
fi

echo "Using BUILD_TOOLS=$BUILD_TOOLS"
echo "Using ANDROID_JAR=$ANDROID_JAR"

WORK="$(mktemp -d "${TMPDIR:-/tmp}/ghostport-build-XXXXXX")"
trap 'rm -rf "$WORK"' EXIT
mkdir -p \
  "$WORK/stubs" \
  "$WORK/daemon" \
  "$WORK/dex_daemon" \
  "$WORK/assets" \
  "$WORK/res_compiled" \
  "$WORK/gen" \
  "$WORK/app_classes" \
  "$WORK/dex_app" \
  "$DIST_DIR"

echo "[1/6] Cross-compiling Go engine (linux/arm64) -> assets/ghostport-engine..."
(
  cd "$ROOT_DIR/engine"
  GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
    go build -trimpath -ldflags="-s -w" -o "$WORK/assets/ghostport-engine" .
)
cp "$WORK/assets/ghostport-engine" "$DIST_DIR/ghostport-engine"

echo "[2/6] Compiling hidden Android API stubs..."
STUB_SRCS=()
while IFS= read -r f; do
  STUB_SRCS+=("$f")
done < <(find "$ROOT_DIR/stubs" -name '*.java' | sort)
javac --release 11 -classpath "$ANDROID_JAR" -d "$WORK/stubs" "${STUB_SRCS[@]}"

echo "[3/6] Compiling GhostPort daemon & CLI -> assets/ghostport-ctl.dex..."
DAEMON_SRCS=()
while IFS= read -r f; do
  DAEMON_SRCS+=("$f")
done < <(find "$ROOT_DIR/daemon/src" -name '*.java' | sort)
javac --release 11 -classpath "$WORK/stubs:$ANDROID_JAR" -d "$WORK/daemon" "${DAEMON_SRCS[@]}"

DAEMON_CLASSES=()
while IFS= read -r f; do
  DAEMON_CLASSES+=("$f")
done < <(find "$WORK/daemon" -name '*.class' | sort)
"$BUILD_TOOLS/d8" --min-api 30 --lib "$ANDROID_JAR" --lib "$WORK/stubs" \
  --output "$WORK/dex_daemon" "${DAEMON_CLASSES[@]}"
cp "$WORK/dex_daemon/classes.dex" "$WORK/assets/ghostport-ctl.dex"
cp "$WORK/dex_daemon/classes.dex" "$DIST_DIR/ghostport-ctl.dex"

echo "[4/6] Compiling Android resources & bundling assets via aapt2..."
"$BUILD_TOOLS/aapt2" compile --dir "$ROOT_DIR/app/res" -o "$WORK/res_compiled/res.zip"
"$BUILD_TOOLS/aapt2" link \
  -I "$ANDROID_JAR" \
  --manifest "$ROOT_DIR/app/AndroidManifest.xml" \
  -A "$WORK/assets" \
  --java "$WORK/gen" \
  -o "$WORK/unsigned.apk" \
  "$WORK/res_compiled/res.zip"

echo "[5/6] Compiling GhostPort Android app -> classes.dex..."
APP_SRCS=("$WORK/gen/io/ghostport/app/R.java")
while IFS= read -r f; do
  APP_SRCS+=("$f")
done < <(find "$ROOT_DIR/app/src/io/ghostport/app" -name '*.java' | sort)
javac --release 11 -classpath "$ANDROID_JAR" -d "$WORK/app_classes" "${APP_SRCS[@]}"

APP_CLASSES=()
while IFS= read -r f; do
  APP_CLASSES+=("$f")
done < <(find "$WORK/app_classes" -name '*.class' | sort)
"$BUILD_TOOLS/d8" --min-api 30 --lib "$ANDROID_JAR" \
  --output "$WORK/dex_app" "${APP_CLASSES[@]}"

echo "[6/6] Packaging, zipaligning, and signing dist/GhostPort.apk..."
(cd "$WORK/dex_app" && zip -q "$WORK/unsigned.apk" classes*.dex)
"$BUILD_TOOLS/zipalign" -f 4 "$WORK/unsigned.apk" "$WORK/aligned.apk"

if [[ ! -f "$KEYSTORE" ]]; then
  echo "Generating local dev keystore at $KEYSTORE..."
  keytool -genkeypair -v \
    -keystore "$KEYSTORE" \
    -storepass "$STORE_PASS" \
    -keypass "$KEY_PASS" \
    -alias "$KEY_ALIAS" \
    -keyalg RSA -keysize 2048 -validity 10000 \
    -dname "CN=GhostPort Dev,O=GhostPort,C=US" >/dev/null 2>&1
fi

"$BUILD_TOOLS/apksigner" sign \
  --ks "$KEYSTORE" \
  --ks-key-alias "$KEY_ALIAS" \
  --ks-pass "pass:$STORE_PASS" \
  --key-pass "pass:$KEY_PASS" \
  --out "$DIST_DIR/GhostPort.apk" \
  "$WORK/aligned.apk"
"$BUILD_TOOLS/apksigner" verify "$DIST_DIR/GhostPort.apk"

ls -lh "$DIST_DIR/GhostPort.apk" "$DIST_DIR/ghostport-engine" "$DIST_DIR/ghostport-ctl.dex"
echo "BUILD_OK"
