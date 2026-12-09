# PodPloy roadmap

PodPloy is a free, open-source (by [SyenaLabs](https://syenalabs.com)) alternative to Dokploy and Coolify that runs on a lighter engine: one Go binary driving **rootless Podman** and **systemd Quadlets**. No Docker daemon, no Kubernetes, no Node runtime.

This file lists the enhancements that take PodPloy from "deploys a container" to a complete, functionality-first deployment platform. Status markers:

- `[x]` shipped
- `[~]` partly shipped (see note)
- `[ ]` planned

## 1. CI/CD: Git to running app (top priority)

The flow every user needs: pick a repository, build, deploy, see logs and status, deploy again automatically on every push, and roll back in one click.

- [x] **Application page.** Every app gets its own page (`#app/<id>`) with status, live URL, running commit, quick actions and tabs for Deployments, Logs, Webhooks & triggers, and Settings.
- [x] **Live build logs.** Clone and build output streams line by line to the browser over Server-Sent Events while the job runs (previously the build log only appeared when the build finished).
- [x] **Deployment stages.** Each deployment records its current stage (queued, clone, build, release, health check) and a duration; the UI shows a stage tracker.
- [x] **Commit metadata.** Deployments store the full commit SHA, branch, commit message and author, shown in history.
- [x] **Redeploy any commit.** Rebuild exactly the commit of a past deployment (fetches that SHA, not the branch tip).
- [x] **Rollback to any successful deployment** from the history list, not just "the previous one".
- [x] **Cancel deployments.** Cancel queued, waiting-for-approval, scheduled and running deployments; a running build is stopped.
- [x] **Superseding.** A new push to a branch supersedes older queued deployments for the same app, so a burst of pushes builds only the latest commit.
- [x] **Deploy hooks.** Each app has a secret deploy-hook URL (`POST /api/hooks/deploy/<token>`) for triggering deploys from any CI system or script; the token can be regenerated.
- [x] **Watch paths (monorepos).** Optional path filters: a push only deploys an app when it changes files under one of its watched paths.
- [x] **Webhook delivery log.** Every webhook received is recorded with its outcome (queued, ignored and why, signature failure), visible on the app page, so "why didn't my push deploy?" has an answer.
- [x] **Crash detection.** After a restart, PodPloy confirms the service stays active before declaring success, even without a health check path; a crash-looping release is rolled back automatically.
- [x] **Image retention.** Old build images are pruned automatically, keeping the last N releases per app (default 5) for rollback.
- [x] **Branch picker.** The app dialog suggests the branches that actually exist in the repository.
- [x] **Static-site build type.** Deploy a plain HTML/JS site (or a built `dist/` folder) without writing a Dockerfile; PodPloy serves it with Caddy.
- [ ] Commit status checks posted back to GitHub/Gitea (needs `statuses: write` on the GitHub App).
- [ ] Pull-request preview deployments on temporary hostnames.
- [x] **Auto-detect builds.** Repos without a Dockerfile are detected (Node with npm/pnpm/yarn/bun, Python with Django/FastAPI/Flask, Go, static HTML) and a Dockerfile is generated and shown in the build log. This is the default build type.
- [x] **Repo picker.** The app dialog lists repositories from connected GitHub/Gitea accounts and imports the chosen one in place.
- [ ] Build cache volumes and parallel builds on multi-core hosts.

## 2. Operating apps

- [x] **Runtime logs** per app with live follow (streamed `podman logs -f`).
- [x] **Per-app resource usage** (CPU, memory, network, PIDs) on the app page.
- [x] **Start / stop / restart** from the app page.
- [x] **Automatic routing.** Changing an app's public hostname regenerates the Caddy routes and reloads Caddy automatically once the edge is set up; no separate "apply edge" step.
- [x] **Richer notifications.** Telegram/email messages include app, commit, message, duration and a dashboard link.
- [x] **Slack/Discord notifications** through an incoming-webhook URL in Settings, with a test button.
- [ ] Scheduled jobs (cron) inside an app's container.
- [ ] Health-check history and uptime graph per app.
- [ ] Log search and download.

## 3. One-click services

- [x] **Template gallery** in the New application dialog: PostgreSQL, MySQL, MariaDB, Redis, MongoDB, MinIO, Meilisearch, Adminer, Uptime Kuma, n8n, Vaultwarden, Gitea, Nginx and a whoami test app. Templates pre-fill image, ports, environment (with generated passwords) and volumes.
- [ ] Multi-container stacks (Podman pods / Quadlet `.kube` or `.pod`).
- [ ] Scheduled database dumps for template databases.

## 4. Product polish

- [x] Roadmap in the repo (this file).
- [x] Deployment list no longer ships every build log to the browser (logs load on demand).
- [x] Streaming endpoints are exempt from the server write timeout so live logs and events do not drop every two minutes.
- [x] Clickable application rows, keyboard-friendly dialogs, clearer empty states.
- [ ] Multiple users and roles.
- [ ] Multi-server agents.
- [ ] Cloudflare API integration to create tunnel hostnames and DNS records automatically.

## Out of scope (by design)

PodPloy stays single-node and single-administrator, manages Podman rather than replacing it, and keeps the dashboard dependency-free (embedded vanilla JS). See `project aim.md` for the full product boundaries.
