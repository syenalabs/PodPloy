package config

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

type Config struct {
	ListenAddr       string
	PublicURL        string
	DataDir          string
	ConfigDir        string
	PodmanBinary     string
	GitBinary        string
	SystemctlBinary  string
	CaddyImage       string
	CloudflaredImage string
	AdminUser        string
	AdminPassword    string
	CookieSecure     bool
	SessionHours     int
	WorkerQueueSize  int
	MaxBuildMinutes  int
}

func Load() (Config, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Config{}, err
	}
	configDir := env("PODPLOY_CONFIG_DIR", filepath.Join(home, ".config", "podploy"))
	if err := os.MkdirAll(configDir, 0700); err != nil {
		return Config{}, err
	}
	loadEnvFile(filepath.Join(configDir, ".env"))
	dataDir := env("PODPLOY_DATA_DIR", filepath.Join(home, ".local", "share", "podploy"))
	if err := os.MkdirAll(dataDir, 0700); err != nil {
		return Config{}, err
	}
	c := Config{
		ListenAddr: env("PODPLOY_LISTEN_ADDR", "127.0.0.1:8100"),
		PublicURL:  env("PODPLOY_PUBLIC_URL", ""),
		DataDir:    dataDir, ConfigDir: configDir,
		PodmanBinary:     env("PODPLOY_PODMAN_BINARY", "podman"),
		GitBinary:        env("PODPLOY_GIT_BINARY", "git"),
		SystemctlBinary:  env("PODPLOY_SYSTEMCTL_BINARY", "systemctl"),
		CaddyImage:       env("PODPLOY_CADDY_IMAGE", "docker.io/library/caddy:2-alpine"),
		CloudflaredImage: env("PODPLOY_CLOUDFLARED_IMAGE", "docker.io/cloudflare/cloudflared:latest"),
		AdminUser:        env("PODPLOY_ADMIN_USER", "admin"),
		AdminPassword:    os.Getenv("PODPLOY_ADMIN_PASSWORD"),
		CookieSecure:     envBool("PODPLOY_COOKIE_SECURE", false),
		SessionHours:     envInt("PODPLOY_SESSION_HOURS", 24),
		WorkerQueueSize:  envInt("PODPLOY_WORKER_QUEUE_SIZE", 20),
		MaxBuildMinutes:  envInt("PODPLOY_MAX_BUILD_MINUTES", 30),
	}
	if c.SessionHours < 1 || c.SessionHours > 720 {
		c.SessionHours = 24
	}
	if c.WorkerQueueSize < 1 || c.WorkerQueueSize > 500 {
		c.WorkerQueueSize = 20
	}
	if c.MaxBuildMinutes < 1 || c.MaxBuildMinutes > 240 {
		c.MaxBuildMinutes = 30
	}
	return c, nil
}

func loadEnvFile(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for s.Scan() {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		if _, exists := os.LookupEnv(k); !exists {
			_ = os.Setenv(k, v)
		}
	}
}
func env(k, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return fallback
}
func envBool(k string, fallback bool) bool {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return fallback
	}
	b, e := strconv.ParseBool(v)
	if e != nil {
		return fallback
	}
	return b
}
func envInt(k string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(k))
	if v == "" {
		return fallback
	}
	n, e := strconv.Atoi(v)
	if e != nil {
		return fallback
	}
	return n
}
func (c Config) Validate() error {
	if c.ListenAddr == "" {
		return fmt.Errorf("PODPLOY_LISTEN_ADDR cannot be empty")
	}
	return nil
}
