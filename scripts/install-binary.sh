#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HOME_DIR="${HOME:?HOME is not set}"
CONFIG_DIR="$HOME_DIR/.config/podploy"
DATA_DIR="$HOME_DIR/.local/share/podploy"
BIN_DIR="$HOME_DIR/.local/bin"
SERVICE_DIR="$HOME_DIR/.config/systemd/user"

need() { command -v "$1" >/dev/null 2>&1 || { echo "Missing required command: $1" >&2; exit 1; }; }
for c in podman systemctl loginctl ldd; do need "$c"; done

if [[ "$(id -u)" -eq 0 ]]; then
  echo "Run this installer as the regular rootless Podman user, not root." >&2
  exit 1
fi

if [[ ! -x "$ROOT/podploy" ]]; then
  echo "The podploy binary is missing from the release directory." >&2
  exit 1
fi

if ldd "$ROOT/podploy" 2>&1 | grep -q 'not found'; then
  echo "A shared library required by the binary is missing. Install libsqlite3-0 and libc6." >&2
  ldd "$ROOT/podploy" >&2
  exit 1
fi

if ! podman info --format '{{.Host.Security.Rootless}}' 2>/dev/null | grep -qx true; then
  echo "Rootless Podman is not available for user $(id -un)." >&2
  exit 1
fi

mkdir -p "$CONFIG_DIR" "$DATA_DIR" "$BIN_DIR" "$SERVICE_DIR"
chmod 700 "$CONFIG_DIR" "$DATA_DIR"
if [[ ! -f "$CONFIG_DIR/.env" ]]; then
  install -m 600 "$ROOT/.env.example" "$CONFIG_DIR/.env"
  echo "Created $CONFIG_DIR/.env. Keep COOKIE_SECURE=true when using HTTPS." 
fi
chmod 600 "$CONFIG_DIR/.env"
install -m 755 "$ROOT/podploy" "$BIN_DIR/podploy"
install -m 644 "$ROOT/podploy.service" "$SERVICE_DIR/podploy.service"

LINGER="$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null || true)"
if [[ "$LINGER" != "yes" ]]; then
  echo "Enabling lingering for $(id -un) (sudo may ask for your password)…"
  sudo loginctl enable-linger "$(id -un)"
fi

systemctl --user daemon-reload
systemctl --user enable podploy.service
# restart (not just start) so a re-install replaces the running old binary
systemctl --user restart podploy.service

printf '\nPodploy binary installed.\n'
printf 'Binary: %s/podploy\n' "$BIN_DIR"
printf 'Config: %s/.env\n' "$CONFIG_DIR"
printf 'Data:   %s\n' "$DATA_DIR"
printf '\nService status:\n'
systemctl --user --no-pager --full status podploy.service || true
if [[ -f "$CONFIG_DIR/bootstrap-admin.txt" ]]; then
  printf '\nOne-time administrator password: %s/bootstrap-admin.txt\n' "$CONFIG_DIR"
fi
