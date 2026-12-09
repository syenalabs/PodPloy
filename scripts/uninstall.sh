#!/usr/bin/env bash
set -euo pipefail

BIN="$HOME/.local/bin/podploy"
SERVICE="$HOME/.config/systemd/user/podploy.service"

systemctl --user disable --now podploy.service 2>/dev/null || true
rm -f "$SERVICE" "$BIN"
systemctl --user daemon-reload

echo "Podploy service and binary removed."
echo "Data, database, encryption key, application env files, and Quadlet definitions were deliberately retained."
echo "Review and remove them manually only after taking backups:"
echo "  $HOME/.config/podploy"
echo "  $HOME/.local/share/podploy"
echo "  $HOME/.config/containers/systemd/podploy-*"
