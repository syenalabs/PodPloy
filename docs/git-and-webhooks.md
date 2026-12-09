# Git providers and webhooks

## Supported providers

- GitHub
- Gitea

Configure an HTTPS clone URL, branch, optional username/access token, and a strong webhook secret. HTTP URLs are allowed for repositories without tokens (for example, trusted private-LAN Gitea); access tokens require HTTPS. URL credentials, query strings and fragments are rejected.

## Webhook configuration

The Git sources page displays the repository webhook URL. Set the webhook content type to `application/json`, select push events, and use the same secret configured in Podploy.

GitHub signature: `X-Hub-Signature-256` using `sha256=<hex HMAC-SHA256>`.  
Gitea signature: `X-Gitea-Signature` (hex HMAC-SHA256); GitHub-compatible signature header is also accepted.

The handler verifies the signature against the raw request body, ignores non-push events and non-branch refs, matches the pushed branch to applications, then queues deployment or approval records.

## Build execution

Podploy uses a shallow branch clone, then Podman builds the Dockerfile. Private Git credentials are passed through Git's environment-based HTTP extra-header configuration, not written into the clone URL or command line. Redirects are disabled while the temporary authorization header is active to reduce credential-forwarding risk.

Only repositories you trust should be connected. Build steps execute under the Podploy Linux account.
