# Caddy and Cloudflare Tunnel

Podploy writes a local Caddyfile and rootless Quadlet definitions. Caddy binds to `127.0.0.1:8080` with hostname matchers; each app hostname proxies to `127.0.0.1:<app-host-port>`. The dashboard hostname proxies to the configured Podploy listener port.

The cloudflared Quadlet uses host networking and a mode-`0600` EnvironmentFile containing `TUNNEL_TOKEN`. Its service command is `tunnel run`.

## Cloudflare Zero Trust configuration

For the remote-managed tunnel, create public-hostname entries pointing to:

```text
http://localhost:8080
```

Create an entry for the dashboard hostname and an entry for each app hostname. Caddy decides which local target receives the request based on the incoming Host header.

Podploy does not manage Cloudflare DNS records or the public-hostname route via the Cloudflare API. Protect the dashboard route with Cloudflare Access. The Tunnel token is highly sensitive; rotate it if the host backup or user account is compromised.
