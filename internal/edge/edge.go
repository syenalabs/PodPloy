package edge

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/syenalabs/podploy/internal/config"
	"github.com/syenalabs/podploy/internal/podman"
)

type Route struct {
	Domain string
	Port   int
	Name   string
}
type Manager struct {
	Cfg    config.Config
	Podman podman.Client
}

var labelRE = regexp.MustCompile(`(?i)^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

func ValidDomain(s string) bool {
	if s == "" {
		return true
	}
	if len(s) > 253 || strings.HasSuffix(s, ".") {
		return false
	}
	for _, label := range strings.Split(s, ".") {
		if !labelRE.MatchString(label) {
			return false
		}
	}
	return true
}

func (m Manager) Apply(ctx context.Context, adminDomain, tunnelToken string, routes []Route) error {
	if !ValidDomain(adminDomain) {
		return fmt.Errorf("invalid dashboard hostname")
	}
	for _, r := range routes {
		if !ValidDomain(r.Domain) || r.Port < 1 || r.Port > 65535 {
			return fmt.Errorf("invalid route: %s", r.Domain)
		}
	}
	caddyPath, err := m.writeCaddyfile(adminDomain, routes)
	if err != nil {
		return err
	}
	edgeDir := filepath.Dir(caddyPath)
	quadletDir := filepath.Join(userHome(), ".config", "containers", "systemd")
	if err := os.MkdirAll(quadletDir, 0700); err != nil {
		return err
	}
	caddyUnit := fmt.Sprintf("[Unit]\nDescription=Podploy Caddy edge proxy\nAfter=network-online.target\nWants=network-online.target\n\n[Container]\nImage=%s\nContainerName=podploy-caddy\nNetwork=host\nVolume=%s:/etc/caddy/Caddyfile:ro,Z\nExec=caddy run --config /etc/caddy/Caddyfile --adapter caddyfile\n\n[Service]\nRestart=always\nTimeoutStartSec=300\n\n[Install]\nWantedBy=default.target\n", m.Cfg.CaddyImage, caddyPath)
	if err := os.WriteFile(filepath.Join(quadletDir, "podploy-caddy.container"), []byte(caddyUnit), 0600); err != nil {
		return err
	}
	if tunnelToken != "" {
		tunnelEnv := filepath.Join(edgeDir, "cloudflared.env")
		if err := os.WriteFile(tunnelEnv, []byte("TUNNEL_TOKEN="+escapeEnv(tunnelToken)+"\n"), 0600); err != nil {
			return err
		}
		tunnelUnit := fmt.Sprintf("[Unit]\nDescription=Podploy Cloudflare Tunnel connector\nAfter=network-online.target podploy-caddy.service\nWants=network-online.target\n\n[Container]\nImage=%s\nContainerName=podploy-cloudflared\nNetwork=host\nEnvironmentFile=%s\nExec=tunnel run\n\n[Service]\nRestart=always\nTimeoutStartSec=300\n\n[Install]\nWantedBy=default.target\n", m.Cfg.CloudflaredImage, tunnelEnv)
		if err := os.WriteFile(filepath.Join(quadletDir, "podploy-cloudflared.container"), []byte(tunnelUnit), 0600); err != nil {
			return err
		}
	}
	if out, err := exec.CommandContext(ctx, m.Cfg.SystemctlBinary, "--user", "daemon-reload").CombinedOutput(); err != nil {
		return fmt.Errorf("systemd daemon-reload: %w: %s", err, strings.TrimSpace(string(out)))
	}
	if err := m.startUnit(ctx, "podploy-caddy.service"); err != nil {
		return err
	}
	if tunnelToken != "" {
		if err := m.startUnit(ctx, "podploy-cloudflared.service"); err != nil {
			return err
		}
	}
	return nil
}

// CaddyfileText renders the Caddy configuration for the dashboard hostname
// and application routes.
func (m Manager) CaddyfileText(adminDomain string, routes []Route) string {
	var b strings.Builder
	b.WriteString("127.0.0.1:8080 {\n  encode zstd gzip\n  @health path /_podploy/health\n  respond @health \"ok\" 200\n")
	if adminDomain != "" {
		fmt.Fprintf(&b, "  @podploy host %s\n  handle @podploy {\n    reverse_proxy 127.0.0.1:%s {\n      flush_interval -1\n    }\n  }\n", adminDomain, portForAdmin(m.Cfg.ListenAddr))
	}
	for i, r := range routes {
		if r.Domain == "" {
			continue
		}
		fmt.Fprintf(&b, "  @app%d host %s\n  handle @app%d {\n    reverse_proxy 127.0.0.1:%d\n  }\n", i, r.Domain, i, r.Port)
	}
	b.WriteString("  respond \"No route configured\" 404\n}\n")
	return b.String()
}

func (m Manager) writeCaddyfile(adminDomain string, routes []Route) (string, error) {
	if !ValidDomain(adminDomain) {
		return "", fmt.Errorf("invalid dashboard hostname")
	}
	for _, r := range routes {
		if !ValidDomain(r.Domain) || r.Port < 1 || r.Port > 65535 {
			return "", fmt.Errorf("invalid route: %s", r.Domain)
		}
	}
	edgeDir := filepath.Join(m.Cfg.DataDir, "edge")
	if err := os.MkdirAll(edgeDir, 0700); err != nil {
		return "", err
	}
	caddyPath := filepath.Join(edgeDir, "Caddyfile")
	// Write in place (not rename) so the file bind-mounted into the running
	// Caddy container sees the new content.
	return caddyPath, os.WriteFile(caddyPath, []byte(m.CaddyfileText(adminDomain, routes)), 0600)
}

// Configured reports whether the Caddy edge has been set up.
func (m Manager) Configured() bool {
	_, err := os.Stat(filepath.Join(userHome(), ".config", "containers", "systemd", "podploy-caddy.container"))
	return err == nil
}

// SyncRoutes rewrites the Caddyfile and reloads Caddy in place (no dropped
// connections), restarting the unit only if the reload fails. It does nothing
// when the edge has not been set up.
func (m Manager) SyncRoutes(ctx context.Context, adminDomain string, routes []Route) error {
	if !m.Configured() {
		return nil
	}
	if _, err := m.writeCaddyfile(adminDomain, routes); err != nil {
		return err
	}
	if _, err := m.Podman.Must(ctx, "exec", "podploy-caddy", "caddy", "reload", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"); err == nil {
		return nil
	}
	return m.startUnit(ctx, "podploy-caddy.service")
}

func (m Manager) startUnit(ctx context.Context, unit string) error {
	if out, err := exec.CommandContext(ctx, m.Cfg.SystemctlBinary, "--user", "restart", unit).CombinedOutput(); err != nil {
		return fmt.Errorf("start %s: %w: %s", unit, err, strings.TrimSpace(string(out)))
	}
	return nil
}
func (m Manager) Status(ctx context.Context) map[string]any {
	out := map[string]any{"caddy": "not-configured", "cloudflared": "not-configured"}
	for _, u := range []string{"podploy-caddy.service", "podploy-cloudflared.service"} {
		b, e := exec.CommandContext(ctx, m.Cfg.SystemctlBinary, "--user", "is-active", u).CombinedOutput()
		s := strings.TrimSpace(string(b))
		if e != nil && s == "" {
			s = "inactive"
		}
		if u == "podploy-caddy.service" {
			out["caddy"] = s
		} else {
			out["cloudflared"] = s
		}
	}
	return out
}
func (m Manager) Restart(ctx context.Context, unit string) error {
	if unit != "podploy-caddy.service" && unit != "podploy-cloudflared.service" {
		return fmt.Errorf("unsupported edge service")
	}
	return m.startUnit(ctx, unit)
}
func portForAdmin(addr string) string {
	_, port, err := net.SplitHostPort(addr)
	if err == nil && port != "" {
		return port
	}
	return "8100"
}
func userHome() string { h, _ := os.UserHomeDir(); return h }
func escapeEnv(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(s, "\\", "\\\\"), "\"", "\\\""), "\n", "")
}
