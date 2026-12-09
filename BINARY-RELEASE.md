# Podploy Linux amd64 binary release

This bundle contains the prebuilt Podploy executable for Linux x86-64, its user-systemd unit, an example environment file, and an installer.

## Requirements

- Ubuntu or another glibc-based Linux x86-64 system.
- Rootless Podman configured for the account that runs Podploy.
- `systemd` user services and `loginctl`.
- Runtime SQLite library (`libsqlite3-0` on Ubuntu).

## Install

Extract the archive, then run as the normal Linux user (not root):

```bash
chmod +x scripts/install-binary.sh
./scripts/install-binary.sh
```

The installer preserves an existing `~/.config/podploy/.env`, database, master key, and Podman workloads. It installs the binary to `~/.local/bin/podploy`, installs a user service, and starts it.

## First login

The dashboard listens on `127.0.0.1:8100`. With the default HTTPS-cookie setting, access it through the configured HTTPS hostname behind Caddy and Cloudflare Tunnel. For local HTTP-only testing, set `PODPLOY_COOKIE_SECURE=false` in `~/.config/podploy/.env` and restart the service.

The initial password is generated in `~/.config/podploy/bootstrap-admin.txt` unless `PODPLOY_ADMIN_PASSWORD` is set before first startup. The one-time file is deleted after the first successful login.

## Service commands

```bash
systemctl --user status podploy.service
journalctl --user -u podploy.service -f
systemctl --user restart podploy.service
```

## Important

This binary is dynamically linked to SQLite and glibc. It is built for Linux x86-64, not ARM64. For another architecture, build from source on that architecture. The app build/deploy worker invokes Podman on the target host; it is not a remote build service.
