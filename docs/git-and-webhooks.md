# Git providers and webhooks

## Supported providers

- GitHub (GitHub App, one click)
- Gitea (OAuth2)
- Either provider with a manual access token (fallback)

## Connect GitHub (recommended)

Git sources → GitHub → **Connect GitHub**. Optionally enter an organization name first to create the App under that org (you must be an org owner).

1. PodPloy sends GitHub an App *manifest* and you land on GitHub's "Create GitHub App" page. Click **Create**.
2. GitHub sends you back to PodPloy with a one-time code. PodPloy exchanges it for the App's ID, private key and webhook secret and stores them encrypted.
3. You are sent straight on to **Install** the App. Pick "All repositories" or only the ones PodPloy should deploy.
4. Back in PodPloy, choose the account under **Import repository**, pick a repo and import it.

The App only asks for `Contents: read` and `Metadata: read`. Clones use short-lived (1 hour) installation tokens minted on demand, so no long-lived token is stored. To give PodPloy access to more repos later, use **Install on repos** in the Connected accounts table (or GitHub → Settings → Applications → Installed GitHub Apps → Configure).

Push-to-deploy: the App's webhook points to `<public URL>/webhooks/github-app/<connection id>` and is signed with the App's secret, so there is nothing to configure per repository. GitHub must be able to reach that URL, so set `PODPLOY_PUBLIC_URL` (see below) *before* clicking Connect. If the dashboard is only reachable on localhost or a private IP, the App is created without a webhook; deploys then have to be started by hand.

## Connect Gitea

1. In Gitea: **Settings → Applications → Manage OAuth2 Applications**, create an application, and paste the **Redirect URI** shown on PodPloy's Git sources page (`<public URL>/git/gitea/callback`). Leave "Confidential client" checked.
2. In PodPloy, enter the Gitea URL, client ID and client secret, then click **Connect Gitea**. You are sent to Gitea to approve access and returned to PodPloy.
3. Import a repository. PodPloy creates a signed push webhook on that repo automatically (needs Gitea to be able to reach PodPloy; Gitea's `[webhook] ALLOWED_HOST_LIST` must allow private addresses if both run on a LAN).

Gitea access tokens expire; PodPloy refreshes them automatically with the stored refresh token. If a refresh ever fails, remove the connection and connect again.

## Public URL

`PODPLOY_PUBLIC_URL` in `~/.config/podploy/.env` (for example `https://deploy.example.com`) tells PodPloy the address providers should redirect to and post webhooks to. When unset, PodPloy uses the address you opened the dashboard at. Restart PodPloy after changing it.

## Manual token (fallback)

Configure an HTTPS clone URL, branch, optional username/access token, and a strong webhook secret. HTTP URLs are allowed for repositories without tokens (for example, trusted private-LAN Gitea); access tokens require HTTPS. URL credentials, query strings and fragments are rejected.

## Webhook configuration

The Git sources page displays the repository webhook URL. Set the webhook content type to `application/json`, select push events, and use the same secret configured in Podploy.

GitHub signature: `X-Hub-Signature-256` using `sha256=<hex HMAC-SHA256>`.  
Gitea signature: `X-Gitea-Signature` (hex HMAC-SHA256); GitHub-compatible signature header is also accepted.

The handler verifies the signature against the raw request body, ignores non-push events and non-branch refs, matches the pushed branch to applications, then queues deployment or approval records.

## Deploy hooks, watch paths and delivery log

- **Deploy hook.** On an application's *Webhooks & triggers* tab, generate a deploy-hook URL. `POST` to it (no body needed) to queue a deploy of the configured branch from any CI system. Regenerating the URL invalidates the old one. Treat it like a password.
- **Watch paths.** Optional, one path prefix per line (for example `services/api/`). A push only deploys the app when at least one changed file is under a watched path. Manual deploys and deploy hooks always run.
- **Delivery log.** Every webhook PodPloy receives is recorded with its outcome (queued, ignored and why, or rejected for a bad signature) and shown on the app page.

## Build execution

Podploy uses a shallow branch clone, then Podman builds the Dockerfile. Private Git credentials are passed through Git's environment-based HTTP extra-header configuration, not written into the clone URL or command line. Redirects are disabled while the temporary authorization header is active to reduce credential-forwarding risk.

Only repositories you trust should be connected. Build steps execute under the Podploy Linux account.
