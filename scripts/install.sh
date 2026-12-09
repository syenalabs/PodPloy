#!/usr/bin/env bash
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
HOME_DIR="${HOME:?HOME is not set}"
CONFIG_DIR="${PODPLOY_CONFIG_DIR:-$HOME_DIR/.config/podploy}"
DATA_DIR="${PODPLOY_DATA_DIR:-$HOME_DIR/.local/share/podploy}"
BIN_DIR="$HOME_DIR/.local/bin"
SERVICE_DIR="$HOME_DIR/.config/systemd/user"

need() { command -v "$1" >/dev/null 2>&1 || { echo "Missing required command: $1" >&2; exit 1; }; }
for c in go podman buildah git systemctl loginctl; do need "$c"; done

if [[ "$(id -u)" -eq 0 ]]; then
  echo "Run this installer as the normal rootless Podman user, not root." >&2
  exit 1
fi

if ! podman info --format '{{.Host.Security.Rootless}}' 2>/dev/null | grep -qx true; then
  echo "Podman is not available in rootless mode for user $(id -un)." >&2
  exit 1
fi

if [[ ! -f /usr/include/sqlite3.h ]]; then
  echo "SQLite development headers are missing. Install: sudo apt install libsqlite3-dev" >&2
  exit 1
fi

mkdir -p "$CONFIG_DIR" "$DATA_DIR" "$BIN_DIR" "$SERVICE_DIR"
chmod 700 "$CONFIG_DIR" "$DATA_DIR"
if [[ ! -f "$CONFIG_DIR/.env" ]]; then
  install -m 600 "$ROOT/.env.example" "$CONFIG_DIR/.env"
  echo "Created $CONFIG_DIR/.env. Review it before exposing Podploy through HTTPS."
fi
chmod 600 "$CONFIG_DIR/.env"

pushd "$ROOT" >/dev/null
export CGO_ENABLED=1
go test ./...
go vet ./...
go build -trimpath -ldflags='-s -w' -o "$BIN_DIR/podploy" ./cmd/podploy
popd >/dev/null
chmod 755 "$BIN_DIR/podploy"

install -m 644 "$ROOT/deploy/systemd/podploy.service" "$SERVICE_DIR/podploy.service"

LINGER="$(loginctl show-user "$(id -un)" -p Linger --value 2>/dev/null || true)"
if [[ "$LINGER" != "yes" ]]; then
  echo "Enabling systemd lingering for $(id -un) (sudo permission may be requested)…"
  sudo loginctl enable-linger "$(id -un)"
fi

systemctl --user daemon-reload
systemctl --user enable podploy.service
# restart (not just start) so a re-install replaces the running old binary
systemctl --user restart podploy.service

printf '\nPodploy installed.\n'
printf 'Dashboard listener: 127.0.0.1:8100\n'
printf 'Config: %s/.env\n' "$CONFIG_DIR"
printf 'Data:   %s\n' "$DATA_DIR"
printf '\nService status:\n'
systemctl --user --no-pager --full status podploy.service || true
if [[ -f "$CONFIG_DIR/bootstrap-admin.txt" ]]; then
  printf '\nFirst-run credentials: %s/bootstrap-admin.txt\n' "$CONFIG_DIR"
  printf 'The bootstrap file is removed automatically after the first successful admin login.\n'
fi
