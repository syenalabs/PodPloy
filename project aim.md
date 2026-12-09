# Podploy — Project Aim and Product Specification

**Project:** Podploy  
**Publisher:** SyenaLabs  
**Release baseline:** 0.1.0  
**Implementation:** One Go service with embedded dashboard assets  
**Target platform:** Single Ubuntu Linux server using rootless Podman

## 1. Product aim

Podploy aims to provide a compact, self-hosted deployment control plane for developers who want to deploy and operate applications directly on a Linux server without adopting Docker Engine, Kubernetes, or a large orchestration stack.

The product uses Podman as its container runtime and keeps runtime operations native to Podman. Podploy supplies the dashboard, Git integrations, build/deployment queue, application lifecycle, reverse-proxy configuration, tunnel connector management, basic host telemetry, backups, notifications, and audit history around that runtime.

The core product principle is:

> Podploy manages Podman; it does not replace Podman.

The first release deliberately targets one Ubuntu host and one administrator. It is intended for personal infrastructure and trusted projects, not as a public multi-tenant PaaS.

## 2. Final architecture decisions

| Concern | Decision |
|---|---|
| Primary language | Go |
| Application shape | One Go backend process plus its in-process deployment worker |
| Dashboard | Embedded HTML, CSS and vanilla JavaScript; no React/Node runtime |
| HTTP/API | Go `net/http` |
| Persistence | SQLite through cgo and the system SQLite library |
| Runtime | Rootless Podman |
| Image build | Podman build / Buildah backend |
| Application service lifecycle | systemd user services generated from Podman Quadlet files |
| Source providers | GitHub and Gitea |
| Git transport | HTTP(S) clone URL and optional access token |
| CI/CD | Native Podploy worker and signed provider webhooks |
| Reverse proxy | Caddy in a rootless Podman Quadlet |
| Public connectivity | Cloudflare Tunnel (`cloudflared`) in a rootless Podman Quadlet |
| Backups | SQLite online snapshots and Podman volume export/import |
| Notifications | Telegram and SMTP with TLS required |
| Deployment scope | Single node |

SQLite is linked through cgo instead of an external Go ORM or database driver. This avoids downloading third-party modules for the core binary, but requires `CGO_ENABLED=1`, a C compiler, and SQLite development headers (`libsqlite3-dev` on Ubuntu).

## 3. Main feature set

### 3.1 Dashboard and host telemetry

- Overview of running and total containers, configured applications, queued/approval/running deployments, and Podman availability.
- Hostname, architecture, CPU core count, CPU utilization sample, load average, memory use, root filesystem use, uptime, and network RX/TX rate sample.
- Live deployment status/log events over Server-Sent Events.
- Dashboard polling for host/runtime summaries.

Telemetry is a lightweight host snapshot, not a full observability or long-term metrics system. Network totals omit loopback and common virtual container interfaces to reduce double counting. Podman stats are displayed where the installed Podman version supports them.

### 3.2 Rootless Podman management

- Container inventory, start, stop, restart, pause, unpause, remove, and log retrieval.
- Restricted one-shot diagnostics inside a selected container. No host shell is exposed through the UI.
- Image inventory, pull, and remove.
- Named volume list, create, remove, export backup, and restore.
- Podman network list, create, and remove for supported bridge/macvlan/ipvlan drivers.
- Registry login/logout and use of the Podman auth file for image pulls and builds.
- Rootless runtime verification at startup and in `podploy doctor`.

### 3.3 GitHub and Gitea source control

- Register repositories from GitHub or Gitea.
- Store clone URL, default branch, optional username, access token, and webhook secret.
- Encrypt repository tokens and webhook secrets with AES-GCM using a local 32-byte master key.
- Test a configured source with `git ls-remote`.
- Generate repository-specific webhook endpoints.
- Verify GitHub `X-Hub-Signature-256` or Gitea `X-Gitea-Signature` signatures using HMAC-SHA256 over the raw webhook body.
- Process push events and match branch names to configured applications.

Only HTTP(S) clone URLs are accepted in this release. If an access token is configured, HTTPS is required. SSH deploy keys and OAuth app authorization are not included.

### 3.4 Native CI/CD and app deployment

- Define an application using a connected repository, branch, Dockerfile path, ports, optional health path, optional public domain, and environment variables.
- Automatic push-triggered deployment or manual deployment.
- Optional manual approval before execution.
- Persisted job queue and scheduled deployment records in SQLite.
- Sequential worker executes clone, image build, Quadlet generation, systemd reload, and service restart.
- Deployment log history and current/previous image references.
- Optional HTTP health check requiring a 2xx or 3xx result.
- On failed service start or health check, restore the previous Quadlet and attempt to restart the previous image.
- Manual rollback to a prior successful image.
- Recovery of jobs marked running when Podploy restarts.

Deployment builds execute under the same Linux user as Podploy through rootless Podman. This release does not provide a hardened build sandbox. Repositories and Dockerfiles must be trusted.

### 3.5 Host and bridge networking

Application network mode defaults to bridge. Bridge mode publishes only to `127.0.0.1` on the selected host port so the app is reachable from Caddy without automatically exposing it to the LAN.

Optional host mode writes `Network=host` in the application's Quadlet. It supports software that needs direct access to host-reachable LAN devices or host network discovery. In host mode, the host port and container port must match, no port mapping is generated, and network isolation is reduced. The operator is responsible for the application's bind address and host firewall.

### 3.6 Caddy and Cloudflare Tunnel

- Generate a Caddyfile with hostname-based reverse-proxy routes.
- Run Caddy as a rootless Podman Quadlet, bound to `127.0.0.1:8080` on the host network.
- Configure an optional dashboard hostname and app hostnames.
- Store the Cloudflare Tunnel token encrypted in SQLite and write the connector's environment file with mode `0600`.
- Run `cloudflared` as a rootless Podman Quadlet using host networking.
- Expose Caddy/Tunnel service status and restart actions.

Cloudflare's remote-managed tunnel hostname route must point to `http://localhost:8080` in Cloudflare Zero Trust. Podploy does not call the Cloudflare account API to create DNS records or configure the public-hostname service in this release. The Tunnel is not authentication; put Cloudflare Access or an equivalent access policy in front of the dashboard hostname.

### 3.7 Secrets and authentication

- First-run administrator bootstrap with a random generated password file when no explicit password is provided.
- Password storage uses PBKDF2-HMAC-SHA256 with a per-user random salt.
- Login sessions persist in SQLite and use random tokens stored as SHA-256 hashes.
- HTTP-only session cookie, CSRF double-submit token, SameSite=Lax, configurable Secure flag.
- Login rate limiting per remote IP.
- Password change revokes all sessions.
- AES-GCM encryption for repository tokens, webhook secrets, application environment configuration, Cloudflare token, Telegram token, SMTP credentials/settings.
- Audit trail for sensitive administrative actions.

The master key lives at `~/.config/podploy/master.key`, mode `0600`. Database backups must be paired with that key. Generated app environment files and the Cloudflare connector environment file are plaintext at rest, mode `0600`, under the user's private data directory. Podman registry auth data is base64-encoded by Podman, not encrypted; the auth file is mode `0600` under a mode `0700` directory.

### 3.8 Backups and restore

- SQLite online database snapshot.
- Named Podman volume export to a tar archive.
- Volume import into an existing volume.
- Authenticated download of backups.

Volume import may merge files into the existing volume and overwrite matching paths. A pre-restore backup is strongly recommended. Database restore is offline/manual: stop Podploy, retain the current database, restore the snapshot as `podploy.db`, ensure the corresponding `master.key` is present, and restart the service. Do not attempt to restore a SQLite database through Podman's volume-import operation.

### 3.9 Notifications

- Telegram Bot API notification for successful or failed deployments.
- SMTP email notifications.
- SMTP on port 465 uses implicit TLS; other ports require STARTTLS. Plaintext fallback is refused.
- Separate test actions for Telegram and email.

### 3.10 Scheduling and deployment approvals

- Schedule an application deployment between 30 seconds and 365 days in the future.
- Scheduler polls SQLite every five seconds and enqueues due jobs.
- Scheduled deployments survive service restarts.
- If an application requires manual approval, a due scheduled job transitions to `waiting_approval`.
- Scheduled jobs can be canceled before they become due.

## 4. Security assumptions and threat model

Podploy is an administrator tool. A user who can sign into the dashboard can control containers, images, volumes, app deployments, local routing, and rootless services for the Podploy Linux account. Treat dashboard access as privileged access to that account's container environment.

- Keep the dashboard listener on loopback unless a deliberate, firewall-protected design requires otherwise.
- Use Cloudflare Access or another identity-aware gateway for the public admin hostname.
- Set `PODPLOY_COOKIE_SECURE=true` behind HTTPS.
- Protect `master.key`, the data directory, the `.env` file, registry auth file, and generated Quadlet/environment files.
- Only connect trusted Git repositories. Dockerfile build instructions are not isolated from the Podploy user's environment by a dedicated sandbox.
- Use bridge mode by default. Host network mode should be a deliberate exception for LAN-device access.
- Keep Podman API sockets private; Podploy calls the Podman CLI and does not expose the Podman API remotely.
- Keep system backups off-host and protected; Podploy's built-in download endpoints are authenticated but do not implement off-site replication or retention policy.

## 5. Deliberate non-goals for this single-server release

- Multi-server control plane, agents, cluster scheduling, cross-host failover, and tunnel replicas.
- Kubernetes, Docker Swarm, Docker Engine, Compose project orchestration.
- Public multi-tenant PaaS, multiple users, team/RBAC authorization, organization-level audit permissions.
- Running untrusted user code in a hardened disposable build sandbox.
- SSH Git clone/deploy keys, provider OAuth apps, or arbitrary Git hosts beyond HTTP(S) repository URLs.
- Creating Cloudflare DNS/public-hostname routes through the Cloudflare API.
- Hosting an embedded private OCI registry. The registry page manages login credentials for external registries.
- Blue/green or canary deployment orchestration, multi-region traffic policy, or automated traffic shifting.
- Full metrics retention, alert rules, tracing, log aggregation, or automatic log rotation/retention management.

## 6. Current operational paths

| Item | Default path/value |
|---|---|
| Dashboard/API | `127.0.0.1:8100` |
| Caddy local origin | `127.0.0.1:8080` |
| Config | `~/.config/podploy/` |
| Encryption key | `~/.config/podploy/master.key` |
| Database | `~/.local/share/podploy/podploy.db` |
| Backups | `~/.local/share/podploy/backups/` |
| Build workspaces | `~/.local/share/podploy/work/` |
| App env files | `~/.local/share/podploy/apps/<slug>/app.env` |
| Caddyfile | `~/.local/share/podploy/edge/Caddyfile` |
| Cloudflare env | `~/.local/share/podploy/edge/cloudflared.env` |
| Generated user Quadlets | `~/.config/containers/systemd/podploy-*.container` |
| Podploy user service | `podploy.service` |

## 7. Acceptance checks for release 0.1.0

- `go test ./...` passes.
- `go vet ./...` passes.
- `go build ./cmd/podploy` succeeds with cgo enabled and SQLite development headers installed.
- `podploy doctor` reports rootless Podman and SQLite headers.
- `/api/health` responds without authentication.
- Administrator login sets persistent session and CSRF cookies.
- Authenticated API rejects missing/invalid CSRF on write methods.
- Repository and app IDs returned by SQLite inserts are real row IDs.
- GitHub/Gitea webhook signature verification is implemented.
- Scheduled jobs are persisted and promoted to queued/approval states at their due time.
- Rootless Quadlet definitions are generated for app, Caddy and cloudflared services.

The development container used to produce this archive does not provide a Podman daemon/CLI, so actual image build, container lifecycle, Caddy startup, and tunnel operation must be validated on the target Ubuntu server after installation.
