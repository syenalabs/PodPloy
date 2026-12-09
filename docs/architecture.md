# Architecture

Podploy is one Go process with an HTTP control plane and an in-process serialized deployment worker. Static dashboard assets are embedded at compile time. There is no React build step, Node runtime, message broker, or separate worker service.

```text
Browser
  |
  v
Podploy Go service (127.0.0.1:8100)
  |-- session / CSRF / API handlers
  |-- SQLite database + AES-GCM secret encryption
  |-- GitHub/Gitea webhook handlers
  |-- native deployment queue + scheduler
  |-- Podman CLI adapter
  |-- Caddy / cloudflared Quadlet generator
  |-- Telegram + SMTP notifications
  |
  v
Rootless Podman + systemd user manager
  |-- podploy-app-<slug>.service (Quadlet)
  |-- podploy-caddy.service (Quadlet)
  `-- podploy-cloudflared.service (Quadlet)

Cloudflare Tunnel -> localhost:8080 -> Caddy -> local app port
```

## Trust boundaries

- The Go service executes as the `pinkman`-style normal Linux account, never as root.
- The Podman CLI calls run as that same account; the Podman API socket is not published.
- Builds are trusted-code execution under the rootless account; they are not a hostile-code sandbox.
- The dashboard defaults to loopback. Caddy also binds only to loopback. The public path is through the Cloudflare Tunnel.
- Rootless app host-network mode is optional and explicitly reduces network isolation.
