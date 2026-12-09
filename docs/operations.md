# Operations checklist

## Service

```bash
podploy doctor
systemctl --user status podploy.service
journalctl --user -u podploy.service -f
```

## Quadlet applications

```bash
systemctl --user status podploy-app-<slug>.service
journalctl --user -u podploy-app-<slug>.service -f
systemctl --user restart podploy-app-<slug>.service
```

Generated Quadlets are in `~/.config/containers/systemd/`. The app's environment file is in `~/.local/share/podploy/apps/<slug>/app.env`.

## Edge

```bash
systemctl --user status podploy-caddy.service
journalctl --user -u podploy-caddy.service -f
systemctl --user status podploy-cloudflared.service
journalctl --user -u podploy-cloudflared.service -f
```

Caddyfile: `~/.local/share/podploy/edge/Caddyfile`. Cloudflare token environment file: `~/.local/share/podploy/edge/cloudflared.env`.

## Rootless Podman

```bash
podman info --format '{{.Host.Security.Rootless}}'
podman ps -a
podman images
podman volume ls
podman network ls
```

## Ports

- Podploy API: `127.0.0.1:8100` by default.
- Caddy: `127.0.0.1:8080`.
- App bridge ports are published to `127.0.0.1` only.
- Host networking uses the selected host port directly and can expose it on LAN interfaces depending on the app bind address.
