#!/usr/bin/env bash
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "$0")" && pwd)"
DIST_DIR="$ROOT_DIR/dist"
APK_PATH="$DIST_DIR/GhostPort.apk"
PHONE_IP="${1:-192.168.1.138}"
SSH_PORT="${GHOSTPORT_SSH_PORT:-8022}"
SSH_KEY="${GHOSTPORT_SSH_KEY:-${USB_BRIDGE_KEY:-$HOME/.ssh/usb_bridge_ed25519}}"

if [[ ! -f "$APK_PATH" ]]; then
  echo "error: $APK_PATH not found; run ./build.sh first" >&2
  exit 1
fi

SSH_OPTS=(-o BatchMode=yes -o ConnectTimeout=5)
if [[ -f "$SSH_KEY" ]]; then
  SSH_OPTS+=(-i "$SSH_KEY")
fi

echo "=== Deploying GhostPort v1.0.0 to $PHONE_IP:$SSH_PORT ==="
scp "${SSH_OPTS[@]}" -P "$SSH_PORT" "$APK_PATH" "$PHONE_IP":~/GhostPort.apk

ssh "${SSH_OPTS[@]}" -p "$SSH_PORT" "$PHONE_IP" '
set -e
su -c "
set -e
# Stop any legacy fixdd / usbdeck / ghostport supervisor scripts
for p in \$(ps -ef | grep -E \"fixdd/service.sh|usbdeck/supervisor.sh|ghostport/supervisor.sh\" | grep -v grep | awk \"{print \\\$2}\" || true); do
  kill -9 \"\$p\" 2>/dev/null || true
done

# Stop any running legacy or existing daemons and Go engines
for p in \$(pidof fixdd_usbctl usbdeck_ctl usbdeck-dvd ghostport_ctl ghostport-engine 2>/dev/null || true); do
  kill -9 \"\$p\" 2>/dev/null || true
done
sleep 0.4

# Install self-contained GhostPort APK with runtime permissions granted
cp /data/data/com.termux/files/home/GhostPort.apk /data/local/tmp/GhostPort.apk
chmod 644 /data/local/tmp/GhostPort.apk
pm install -r -g /data/local/tmp/GhostPort.apk
rm -f /data/local/tmp/GhostPort.apk

# Launch GhostPort so it self-bootstraps the detached daemon
am force-stop io.ghostport.app
am start -n io.ghostport.app/.MainActivity >/dev/null
sleep 3
echo \"=== Running GhostPort processes ===\"
ps -ef | grep -E \"ghostport_ctl|ghostport-engine|ghostport/supervisor.sh\" | grep -v grep || true
"
rm -f ~/GhostPort.apk
'
