# Security model

## Authentication

- PBKDF2-HMAC-SHA256 password hashes with random salts.
- Random 48-byte session token; SQLite stores only its SHA-256 hash.
- HTTP-only session cookie, CSRF cookie/header pair, SameSite=Lax.
- Configurable Secure cookie flag; set true when browser traffic uses HTTPS.
- Per-IP login rate limit: eight failed attempts within a 15-minute window blocks that IP for 15 minutes.
- Password change revokes all sessions.

## Secret storage

- 32-byte master key at `~/.config/podploy/master.key`, file mode `0600`.
- Repository tokens, webhook secrets, app environment values, Telegram/SMTP settings and Cloudflare token are AES-GCM encrypted in SQLite.
- Deployed applications require environment variables at process start. Their generated `app.env` files are plaintext mode `0600` inside the private Podploy data directory.
- `cloudflared.env` contains the tunnel token as plaintext mode `0600` because the Quadlet environment-file mechanism reads it on service start.
- Podman's registry auth file is not encrypted by Podploy; Podman encodes the credential data. File mode is `0600`; parent data directory is `0700`.

## Deployment trust

Builds execute Dockerfile instructions. A rootless container engine reduces host privilege but does not turn arbitrary Dockerfiles into safe code. Only connect repositories controlled by trusted maintainers. Do not use Podploy as a public multi-tenant build service.

## Network exposure

- Dashboard default: `127.0.0.1:8100`.
- Caddy origin: `127.0.0.1:8080`.
- Cloudflared uses host network to reach the loopback Caddy listener.
- Bridge-mode and custom-network apps publish to loopback by default. An administrator can choose to publish on all interfaces (`0.0.0.0`) per app; that exposes the port on LAN/public addresses, so apply host firewall rules.
- Application volumes may bind-mount host paths the Podploy account can read. Only mount what the app needs, and prefer `:ro`.
- Host-mode apps use the host network namespace and may bind host/LAN interfaces. Use with care and apply host firewall rules.

Cloudflare Tunnel does not authenticate users. Protect the dashboard hostname with Cloudflare Access or another identity-aware access layer.
