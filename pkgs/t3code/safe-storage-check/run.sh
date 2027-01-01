#!/usr/bin/env bash
# Usage: run.sh <directory with the patched desktop app>
# Needs dbus, gdbus, gnome-keyring, xvfb-run and DBUS_CONFIG.
set -euo pipefail

source=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/home" "$work/electron/resources/app"
install -d -m 700 "$work/run"

# Electron finds its files and the app beside its own executable.
for file in "$1"/*; do
  case "${file##*/}" in
    resources) ;;
    t3code) cp "$file" "$work/electron/" ;;
    *) ln -s "$file" "$work/electron/" ;;
  esac
done
cp "$source/package.json" "$source/main.js" "$work/electron/resources/app/"

export HOME="$work/home" XDG_RUNTIME_DIR="$work/run" ELECTRON="$work/electron/t3code"
# shellcheck disable=SC2016 # expanded inside the session
timeout 60 xvfb-run --auto-servernum \
  dbus-run-session --config-file="$DBUS_CONFIG" -- bash -euc '
    printf check | gnome-keyring-daemon --unlock --components=secrets >/dev/null
    gdbus wait --session --timeout 20 org.freedesktop.secrets
    "$ELECTRON" --no-sandbox --disable-gpu --ozone-platform=x11 \
      --password-store=gnome-libsecret
  '
