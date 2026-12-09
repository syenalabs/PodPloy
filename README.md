# Podploy

**A self-hosted deployment control plane for rootless Podman, implemented as one Go service.**

Podploy brings a small deployment workflow, container operations, Git webhooks, scheduled releases, routing, backups, and notifications into one dashboard on a single Ubuntu server. It controls Podman; it does not replace Podman.

## Implementation shape

- One Go backend and worker process. The dashboard HTML/CSS/JavaScript is embedded into the binary; no Node.js runtime or frontend build is required.
- SQLite is accessed through a small cgo wrapper around the system SQLite library. Build with `CGO_ENABLED=1` and install `libsqlite3-dev`.
- Podman runs rootless under the Linux account that runs Podploy.
- Deployments use Git over HTTP(S), Podman image builds, and rootless systemd Quadlet definitions.
- Caddy and `cloudflared` are optional rootless Podman Quadlets managed by the edge page.

## Requirements

- Linux (the packaged installer targets Ubuntu; this build targets Linux amd64).
- Go 1.23 or newer. Prefer the current supported Go release for production builds.
- `gcc`, `libsqlite3-dev`, `podman`, `buildah`, `git`, and `systemd` with a user manager.
- Rootless Podman working for the same user that runs Podploy.
- `loginctl enable-linger <user>` so user services can remain active after logout and start at boot.

Ubuntu packages:

```bash
sudo apt update
sudo apt install -y build-essential libsqlite3-dev podman buildah git curl
```

Install a current Go toolchain using the official Go installation guide: <https://go.dev/doc/install>.

## Install

There are two options:

- **Prebuilt Linux amd64 bundle:** extract `podploy-linux-amd64.zip` and run `./scripts/install-binary.sh`. This avoids installing Go on the server.
- **Build from source:** extract `podploy-source.zip`, then use the source installer below.

For a source install, run as the regular rootless Podman user (not root):

```bash
cd podploy
chmod +x scripts/install.sh
./scripts/install.sh
```

The installer:

1. Confirms Podman is rootless and required build tools are present.
2. Runs tests and `go vet`.
3. Builds the single `podploy` executable.
4. Installs it to `~/.local/bin/podploy`.
5. Installs the user service and enables lingering if needed.
6. Starts `podploy.service`.

The dashboard binds to `127.0.0.1:8100` by default. This avoids exposing the administration interface directly on the LAN. The initial administrator password is written to `~/.config/podploy/bootstrap-admin.txt` with mode `0600` when no `PODPLOY_ADMIN_PASSWORD` was supplied. That one-time file is removed after the first successful login.

## Configuration

The installer copies `.env.example` to `~/.config/podploy/.env`. Review this file. Important settings:

| Variable | Default | Purpose |
|---|---|---|
| `PODPLOY_LISTEN_ADDR` | `127.0.0.1:8100` | Dashboard/API listener |
| `PODPLOY_COOKIE_SECURE` | `true` in example | Set true behind HTTPS; false only for local HTTP testing |
| `PODPLOY_SESSION_HOURS` | `24` | Session lifetime |
| `PODPLOY_MAX_BUILD_MINUTES` | `30` | Maximum build/deploy job duration |
| `PODPLOY_WORKER_QUEUE_SIZE` | `20` | In-memory queue capacity; queued work also remains in SQLite |
| `PODPLOY_CONFIG_DIR` | `~/.config/podploy` | Encryption key and configuration |
| `PODPLOY_DATA_DIR` | `~/.local/share/podploy` | Database, backups, build workspaces, generated app env files |

After changing the environment file:

```bash
systemctl --user restart podploy.service
```

For local HTTP testing, set `PODPLOY_COOKIE_SECURE=false`. For public HTTPS via Cloudflare, keep it `true`.

## First-run operations

```bash
podploy doctor
systemctl --user status podploy.service
journalctl --user -u podploy.service -f
```

Open the dashboard by using the configured route or, for local testing, `http://127.0.0.1:8100` (with secure cookies disabled for HTTP).

## GitHub and Gitea CI/CD

1. In **Git sources**, click **Connect GitHub** (creates and installs a private GitHub App) or **Connect Gitea** (OAuth2), then import a repository. See [docs/git-and-webhooks.md](docs/git-and-webhooks.md). A manual HTTPS clone URL + access token is still available as a fallback.
2. Set a strong webhook secret.
3. In **Applications**, click **New application**. Pick a repository (repos from connected accounts are listed and imported on the spot), a branch, the build type (**Auto-detect**, Dockerfile or Static site), Dockerfile path, build context and optional build arguments, then the container port, host port, network, environment variables, volumes and runtime limits (see *Application settings* below).
4. Configure the webhook URL shown in the dashboard. GitHub/Gitea push events are checked against an HMAC-SHA256 signature before jobs are queued.
5. Choose automatic deployment or manual approval. The native Go worker clones the branch, builds with Podman, writes a Quadlet, reloads user systemd, restarts the service, and runs the optional HTTP health check.

Each application has its own page with live build logs and a stage tracker, deployment history with commit message and author, one-click rollback or rebuild of any past commit, live runtime logs, resource usage, a webhook delivery log, and a secret deploy-hook URL for triggering deploys from any CI system (`curl -X POST <hook-url>`). Watch paths limit a push-triggered deploy to changes under given folders (for monorepos). A new push supersedes older queued builds of the same app.

**Auto-detect** builds a repository that has no Dockerfile: Node.js (npm, pnpm, yarn or bun), Python (Django, FastAPI or Flask through Procfile, requirements.txt or pyproject.toml), Go modules and plain static sites. The generated Dockerfile is printed in the build log; commit it to the repo when you want to customise it. The app should listen on `$PORT` (set to the container port).

Scheduled deployments are stored in SQLite and are evaluated by the worker scheduler every five seconds. They survive a Podploy service restart. If an application requires approval, a scheduled job becomes `waiting_approval` when its scheduled time arrives.

**Only connect repositories you trust.** Dockerfiles execute build instructions through the rootless Podman build engine under the Podploy account. The worker is not a hardened multi-tenant build sandbox.

## Application settings

Every application is created and edited from one dialog (**Applications → New application**, or **Settings** on an existing app).

- **Deploy from**: a Git repository (Podploy clones it and builds the Dockerfile with `podman build`) or a prebuilt Docker image from a registry (Podploy pulls it on every deploy and pins it under a local tag, so rollback returns to the exact image even when `:latest` moves). Log in to private registries under **Registries** first.
- **Build**: Dockerfile path and build context are relative to the repository root; build arguments are passed as `--build-arg` and stored encrypted.
- **Network**: default bridge (isolated), a Podman network created under **Networks** (apps on the same network reach each other by container name, `podploy-app-<name>`), or host networking.
- **Publish ports on**: `127.0.0.1` (default; reach the app through Caddy/Cloudflare Tunnel) or `0.0.0.0` (also reachable on the LAN/public IP; check your firewall). Extra ports take `HOST:CONTAINER[/udp]` lines.
- **Environment variables**: `KEY=VALUE` lines; a pasted `.env` file works. Values are encrypted in SQLite and written to a mode-0600 `app.env` at deploy time.
- **Volumes**: `volume-name:/path` or `/host/path:/path`, with an optional `:ro`. Host directories are created if missing. Volumes are never deleted with the app.
- **Runtime**: restart policy (always / on failure / never), memory and CPU limits, and an optional start command override.

Saved settings apply on the next deploy. **Save & restart** applies them right away on the current image without rebuilding.

## LAN device access for deployed applications

Application network mode defaults to **bridge**. Select **host** only when an application needs direct access to host-reachable devices, discovery, multicast/broadcast, or the host network namespace.

With host mode:

- Set `host_port` equal to `container_port`.
- Podploy writes `Network=host` in the application's Quadlet; no port mapping is created.
- The application binds directly in the host network namespace.
- Network isolation is reduced. The application may expose its listening port on LAN interfaces depending on its bind address and host firewall. Use this only when needed.

## Caddy and Cloudflare Tunnel

The Edge page creates rootless Quadlets for Caddy and `cloudflared`. Caddy listens only on `127.0.0.1:8080`. Cloudflared uses host networking and forwards the Cloudflare tunnel to Caddy.

In Cloudflare Zero Trust, set the tunnel public-hostname service to:

```text
http://localhost:8080
```

Add one public-hostname entry for the Podploy dashboard and each application domain. Podploy creates the matching Caddy host routes locally; DNS/public-hostname configuration remains a Cloudflare dashboard task in this release. Use Cloudflare Access (or an equivalent identity-aware gateway) to protect the admin hostname. A Tunnel is transport, not an admin login system.

## Backups

- **Database backup** creates a consistent SQLite snapshot that can be downloaded.
- **Volume backup** exports a named Podman volume to a tar archive.
- **Volume restore** imports an archive into the existing volume. Podman merges the archive contents; take a fresh backup first.

The database snapshot contains encrypted credentials, but you must also preserve `~/.config/podploy/master.key`. Without that key, encrypted repository tokens, webhook secrets, application environment values, notification credentials, and the Cloudflare token cannot be decrypted. The Podploy backup download is not a substitute for a protected off-host backup strategy.

## Operations

```bash
# status and logs
systemctl --user status podploy.service
journalctl --user -u podploy.service -f

# application service examples
systemctl --user status podploy-app-<slug>.service
journalctl --user -u podploy-app-<slug>.service -f

# rootless Podman
podman ps -a
podman images
podman volume ls
podman network ls

# stop / start Podploy
systemctl --user stop podploy.service
systemctl --user start podploy.service
```

The dashboard includes an audit log, application history, container logs, restricted in-container diagnostic commands, registry login/logout, image inventory/pull/remove, volume management, and network management.

## Security boundaries and current limitations

- Single-node, one administrator account. No multi-user RBAC or multi-server agent protocol.
- Only HTTP(S) Git clone URLs; SSH clone credentials are not implemented.
- Builds run as the rootless Podploy user; this is not a hardened arbitrary-code sandbox. Only attach trusted repositories.
- Cloudflare tunnel hostname/DNS routing is configured in Cloudflare Zero Trust; Podploy configures the local connector and Caddy routes, not the Cloudflare account API.
- The registry page manages credentials for external registries. This release does not host its own private registry server.
- Database restore is a documented offline maintenance operation, not an in-dashboard action. Only volume archives have an in-dashboard restore action.
- No Kubernetes, Compose orchestration, multi-host failover, or tunnel replicas in this single-server release.
- Podman registry auth files encode credentials rather than encrypting them; they are stored under a mode-`0700` data directory and chmodded to `0600`.

See `project aim.md` and the `docs/` directory for the full scope and security model.
