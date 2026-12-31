#!/usr/bin/env bash
# Standalone Linux installer/updater for the optional native Diablet Desktop client.
# Works with a local or remote Diablet server (no Docker or sudo required).
set -euo pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)"
cd "$ROOT_DIR"

OUT_PATH="${HOME:-.}/.local/bin/diablet-desktop"
INSTALL_LAUNCHER=1

usage() {
  cat <<'EOF'
Usage: ./install-desktop.sh [options]

Builds and installs the optional native Linux Diablet Desktop client
(GTK3 + WebKitGTK 4.1 + VTE 2.91, zero Go dependencies, no Docker or sudo
required). Re-running updates the binary without touching your saved config,
bookmarks, presets, or browser sessions.

Options:
  --out PATH      Install binary to PATH (default: ~/.local/bin/diablet-desktop)
  --no-launcher   Skip installing the desktop launcher and icons
  -h, --help      Show this help
EOF
}

while [ $# -gt 0 ]; do
  case "$1" in
    --out)
      if [ $# -lt 2 ] || [ -z "${2:-}" ]; then
        echo "Error: --out requires a file path." >&2
        exit 1
      fi
      OUT_PATH="$2"
      shift 2
      ;;
    --no-launcher)
      INSTALL_LAUNCHER=0
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

distro_install_hint() {
  local id="" like=""
  if [ -r /etc/os-release ]; then
    id="$(awk -F= '$1=="ID"{gsub(/"/,"",$2); print tolower($2)}' /etc/os-release 2>/dev/null || true)"
    like="$(awk -F= '$1=="ID_LIKE"{gsub(/"/,"",$2); print tolower($2)}' /etc/os-release 2>/dev/null || true)"
  fi
  case " $id $like " in
    *" debian "*|*" ubuntu "*|*" pop "*|*" mint "*)
      echo "  sudo apt install libgtk-3-dev libwebkit2gtk-4.1-dev libvte-2.91-dev pkg-config"
      ;;
    *" fedora "*|*" rhel "*|*" centos "*)
      echo "  sudo dnf install gtk3-devel webkit2gtk4.1-devel vte291-devel pkgconf-pkg-config"
      ;;
    *" arch "*|*" cachyos "*|*" manjaro "*)
      echo "  sudo pacman -S gtk3 webkit2gtk-4.1 vte3 pkgconf"
      ;;
    *" suse "*|*" opensuse "*)
      echo "  sudo zypper install gtk3-devel webkit2gtk4-devel vte-devel pkgconf"
      ;;
    *)
      echo "  Install OS development packages for: gtk+-3.0 webkit2gtk-4.1 vte-2.91 pkg-config"
      echo "  See cmd/desktop/README.md for exact distro commands."
      ;;
  esac
}

if [ "$(uname -s)" != "Linux" ]; then
  echo "Error: diablet-desktop currently supports Linux (GTK3 + WebKitGTK 4.1 + VTE 2.91)." >&2
  exit 1
fi

if ! command -v go >/dev/null 2>&1; then
  echo "Error: Go 1.22+ is required to build diablet-desktop (https://go.dev/dl/)." >&2
  exit 1
fi

if ! command -v pkg-config >/dev/null 2>&1 || ! pkg-config --exists gtk+-3.0 webkit2gtk-4.1 vte-2.91; then
  echo "Error: missing native GTK3 / WebKitGTK 4.1 / VTE 2.91 development headers." >&2
  echo "Install them with:" >&2
  distro_install_hint >&2
  exit 1
fi

OUT_DIR="$(dirname "$OUT_PATH")"
mkdir -p "$OUT_DIR"
OUT_ABS="$(cd "$OUT_DIR" && pwd -P)/$(basename "$OUT_PATH")"

TMP_BIN="$(mktemp "${OUT_DIR}/.diablet-desktop.XXXXXX")"
trap 'rm -f "$TMP_BIN"' EXIT

echo "[install-desktop] Building diablet-desktop -> ${OUT_ABS}..."
CGO_ENABLED=1 go build -trimpath -o "$TMP_BIN" ./cmd/desktop
chmod 755 "$TMP_BIN"
mv -f "$TMP_BIN" "$OUT_ABS"
trap - EXIT

LAUNCHER_PATH=""
if [ "$INSTALL_LAUNCHER" -eq 1 ] && [ -n "${HOME:-}" ]; then
  APP_DIR="$HOME/.local/share/applications"
  if mkdir -p "$APP_DIR" 2>/dev/null; then
    ICON_DIR="$HOME/.local/share/icons/hicolor"
    for size in 192 512; do
      if [ -f "cmd/diablet/icons/icon-$size.png" ]; then
        install -Dm644 "cmd/diablet/icons/icon-$size.png" "$ICON_DIR/${size}x${size}/apps/diablet-desktop.png"
      fi
    done
    if command -v gtk-update-icon-cache >/dev/null 2>&1; then
      gtk-update-icon-cache -q -t -f "$ICON_DIR" || true
    fi
    LAUNCHER_PATH="$APP_DIR/diablet-desktop.desktop"
    # Escape backslashes and double quotes for freedesktop Exec quoting.
    EXEC_ESC="${OUT_ABS//\\/\\\\}"
    EXEC_ESC="${EXEC_ESC//\"/\\\"}"
    cat >"$LAUNCHER_PATH" <<EOF
[Desktop Entry]
Type=Application
Name=Diablet Desktop
Icon=diablet-desktop
Comment=Native isolated browser and terminal client for Diablet
Exec="${EXEC_ESC}"
Terminal=false
Categories=Development;Utility;
StartupWMClass=diablet-desktop
EOF
  fi
fi

cat <<EOF

Diablet Desktop installed!

  Binary:   ${OUT_ABS}
EOF
if [ -n "$LAUNCHER_PATH" ]; then
  echo "  Launcher: ${LAUNCHER_PATH}"
fi
case ":${PATH:-}:" in
  *":${OUT_DIR}:"*)
    echo "  Run:      $(basename "$OUT_ABS")"
    ;;
  *)
    echo "  Run:      ${OUT_ABS}"
    echo "            (add ${OUT_DIR} to PATH to run '$(basename "$OUT_ABS")' from anywhere)"
    ;;
esac
echo ""
echo "If Diablet Desktop is currently running, restart it to load the new build."
echo "Your config (~/.config/diablet-desktop/config.json) and browser sessions are preserved."
