package httpui

import (
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/syenalabs/podploy/internal/config"
	"github.com/syenalabs/podploy/internal/deploy"
	"github.com/syenalabs/podploy/internal/edge"
	"github.com/syenalabs/podploy/internal/gitauth"
	"github.com/syenalabs/podploy/internal/podman"
	"github.com/syenalabs/podploy/internal/security"
	"github.com/syenalabs/podploy/internal/store"
)

// Version is the PodPloy release shown in the dashboard and /api/health.
var Version = "0.2.0"

//go:embed web/*
var webFS embed.FS

type Server struct {
	Cfg           config.Config
	DB            *store.DB
	Key           []byte
	Podman        podman.Client
	Worker        *deploy.Worker
	Edge          edge.Manager
	Mux           *http.ServeMux
	Git           *gitauth.Service
	eventsMu      sync.RWMutex
	subscribers   map[chan []byte]struct{}
	loginMu       sync.Mutex
	loginAttempts map[string]loginAttempt
}

type loginAttempt struct {
	Count        int
	WindowStart  time.Time
	BlockedUntil time.Time
}

func New(cfg config.Config, db *store.DB, key []byte, pc podman.Client, worker *deploy.Worker) *Server {
	s := &Server{Cfg: cfg, DB: db, Key: key, Podman: pc, Worker: worker, Edge: edge.Manager{Cfg: cfg, Podman: pc}, Mux: http.NewServeMux(), subscribers: make(map[chan []byte]struct{}), loginAttempts: make(map[string]loginAttempt)}
	if worker != nil && worker.Git != nil {
		s.Git = worker.Git
	} else {
		s.Git = gitauth.New(db, key)
	}
	s.routes()
	s.gitRoutes()
	s.cicdRoutes()
	if worker != nil {
		worker.OnEvent = s.publishEvent
	}
	return s
}
func (s *Server) Handler() http.Handler { return s.securityHeaders(s.Mux) }
func (s *Server) routes() {
	m := s.Mux
	m.HandleFunc("GET /", s.index)
	m.HandleFunc("GET /login", s.loginPage)
	m.HandleFunc("GET /static/", s.static)
	m.HandleFunc("GET /api/health", s.health)
	m.HandleFunc("POST /api/login", s.login)
	m.Handle("POST /api/logout", s.auth(http.HandlerFunc(s.logout)))
	m.Handle("GET /api/me", s.auth(http.HandlerFunc(s.me)))
	m.Handle("GET /api/events", s.auth(http.HandlerFunc(s.events)))
	m.Handle("POST /api/password", s.auth(http.HandlerFunc(s.changePassword)))
	m.Handle("GET /api/overview", s.auth(http.HandlerFunc(s.overview)))
	m.Handle("GET /api/containers", s.auth(http.HandlerFunc(s.containers)))
	m.Handle("GET /api/containers/{id}/logs", s.auth(http.HandlerFunc(s.containerLogs)))
	m.Handle("POST /api/containers/{id}/actions", s.auth(http.HandlerFunc(s.containerAction)))
	m.Handle("POST /api/containers/{id}/exec", s.auth(http.HandlerFunc(s.containerExec)))
	m.Handle("GET /api/images", s.auth(http.HandlerFunc(s.images)))
	m.Handle("POST /api/images/pull", s.auth(http.HandlerFunc(s.imagePull)))
	m.Handle("DELETE /api/images/{id}", s.auth(http.HandlerFunc(s.imageRemove)))
	m.Handle("GET /api/volumes", s.auth(http.HandlerFunc(s.volumes)))
	m.Handle("POST /api/volumes", s.auth(http.HandlerFunc(s.volumeCreate)))
	m.Handle("DELETE /api/volumes/{name}", s.auth(http.HandlerFunc(s.volumeRemove)))
	m.Handle("POST /api/volumes/{name}/backup", s.auth(http.HandlerFunc(s.volumeBackup)))
	m.Handle("GET /api/networks", s.auth(http.HandlerFunc(s.networks)))
	m.Handle("POST /api/networks", s.auth(http.HandlerFunc(s.networkCreate)))
	m.Handle("DELETE /api/networks/{name}", s.auth(http.HandlerFunc(s.networkRemove)))
	m.Handle("GET /api/repositories", s.auth(http.HandlerFunc(s.repositories)))
	m.Handle("POST /api/repositories", s.auth(http.HandlerFunc(s.repositoryCreate)))
	m.Handle("DELETE /api/repositories/{id}", s.auth(http.HandlerFunc(s.repositoryRemove)))
	m.Handle("POST /api/repositories/{id}/test", s.auth(http.HandlerFunc(s.repositoryTest)))
	m.Handle("GET /api/apps", s.auth(http.HandlerFunc(s.apps)))
	m.Handle("POST /api/apps", s.auth(http.HandlerFunc(s.appCreate)))
	m.Handle("GET /api/apps/{id}", s.auth(http.HandlerFunc(s.appGet)))
	m.Handle("PUT /api/apps/{id}", s.auth(http.HandlerFunc(s.appUpdate)))
	m.Handle("POST /api/apps/{id}/apply", s.auth(http.HandlerFunc(s.appApply)))
	m.Handle("POST /api/apps/{id}/deploy", s.auth(http.HandlerFunc(s.appDeploy)))
	m.Handle("POST /api/apps/{id}/schedule", s.auth(http.HandlerFunc(s.appSchedule)))
	m.Handle("POST /api/apps/{id}/actions", s.auth(http.HandlerFunc(s.appAction)))
	m.Handle("POST /api/apps/{id}/rollback", s.auth(http.HandlerFunc(s.appRollback)))
	m.Handle("DELETE /api/apps/{id}", s.auth(http.HandlerFunc(s.appDelete)))
	m.Handle("GET /api/deployments", s.auth(http.HandlerFunc(s.deployments)))
	m.Handle("POST /api/deployments/{id}/approve", s.auth(http.HandlerFunc(s.approveDeployment)))
	m.Handle("POST /api/deployments/{id}/cancel", s.auth(http.HandlerFunc(s.cancelScheduledDeployment)))
	m.Handle("GET /api/edge", s.auth(http.HandlerFunc(s.edgeStatus)))
	m.Handle("POST /api/edge/apply", s.auth(http.HandlerFunc(s.edgeApply)))
	m.Handle("POST /api/edge/restart", s.auth(http.HandlerFunc(s.edgeRestart)))
	m.Handle("GET /api/registries", s.auth(http.HandlerFunc(s.registries)))
	m.Handle("POST /api/registries/login", s.auth(http.HandlerFunc(s.registryLogin)))
	m.Handle("POST /api/registries/logout", s.auth(http.HandlerFunc(s.registryLogout)))
	m.Handle("GET /api/backups", s.auth(http.HandlerFunc(s.backups)))
	m.Handle("POST /api/backups/database", s.auth(http.HandlerFunc(s.databaseBackup)))
	m.Handle("GET /api/backups/{id}/download", s.auth(http.HandlerFunc(s.backupDownload)))
	m.Handle("POST /api/backups/{id}/restore", s.auth(http.HandlerFunc(s.backupRestore)))
	m.Handle("GET /api/audit", s.auth(http.HandlerFunc(s.audit)))
	m.Handle("GET /api/settings", s.auth(http.HandlerFunc(s.settingsGet)))
	m.Handle("POST /api/settings/telegram", s.auth(http.HandlerFunc(s.telegramSave)))
	m.Handle("POST /api/settings/telegram/test", s.auth(http.HandlerFunc(s.telegramTest)))
	m.Handle("POST /api/settings/webhook", s.auth(http.HandlerFunc(s.notifyWebhookSave)))
	m.Handle("POST /api/settings/webhook/test", s.auth(http.HandlerFunc(s.notifyWebhookTest)))
	m.Handle("POST /api/settings/email", s.auth(http.HandlerFunc(s.emailSave)))
	m.Handle("POST /api/settings/email/test", s.auth(http.HandlerFunc(s.emailTest)))
	m.Handle("POST /webhooks/github/{id}", http.HandlerFunc(s.githubWebhook))
	m.Handle("POST /webhooks/gitea/{id}", http.HandlerFunc(s.giteaWebhook))
}
func (s *Server) publishEvent(kind string, data any) {
	payload, err := json.Marshal(map[string]any{"type": kind, "data": data, "at": time.Now().UTC()})
	if err != nil {
		return
	}
	s.eventsMu.RLock()
	defer s.eventsMu.RUnlock()
	for ch := range s.subscribers {
		select {
		case ch <- payload:
		default:
		}
	}
}
func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		writeError(w, 500, "streaming is not supported")
		return
	}
	ch := make(chan []byte, 32)
	s.eventsMu.Lock()
	s.subscribers[ch] = struct{}{}
	s.eventsMu.Unlock()
	defer func() { s.eventsMu.Lock(); delete(s.subscribers, ch); close(ch); s.eventsMu.Unlock() }()
	noWriteTimeout(w)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	fmt.Fprint(w, "event: ready\ndata: {}\n\n")
	flusher.Flush()
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case b := <-ch:
			fmt.Fprintf(w, "event: update\ndata: %s\n\n", b)
			flusher.Flush()
		case <-ticker.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; style-src 'self' 'unsafe-inline'; script-src 'self'; img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'")
		next.ServeHTTP(w, r)
	})
}
func (s *Server) index(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	if _, ok := s.session(r); !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	servePage(w, "web/index.html")
}

var (
	assetVersionsOnce sync.Once
	assetVersions     map[string]string
)

// assetVersion is a short content hash of an embedded web asset.
func assetVersion(name string) string {
	assetVersionsOnce.Do(func() {
		assetVersions = map[string]string{}
		entries, _ := webFS.ReadDir("web")
		for _, e := range entries {
			b, err := webFS.ReadFile("web/" + e.Name())
			if err != nil {
				continue
			}
			sum := sha256.Sum256(b)
			assetVersions[e.Name()] = hex.EncodeToString(sum[:6])
		}
	})
	return assetVersions[name]
}

var staticRef = regexp.MustCompile(`/static/([A-Za-z0-9._-]+\.(?:js|css))`)

// servePage serves an HTML page with versioned asset URLs (?v=<hash>) so a new
// build can never be paired with cached JavaScript or CSS from an old one.
func servePage(w http.ResponseWriter, path string) {
	b, e := webFS.ReadFile(path)
	if e != nil {
		http.Error(w, e.Error(), 500)
		return
	}
	out := staticRef.ReplaceAllFunc(b, func(m []byte) []byte {
		name := string(staticRef.FindSubmatch(m)[1])
		return []byte("/static/" + name + "?v=" + assetVersion(name))
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Write(out)
}
func (s *Server) loginPage(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.session(r); ok {
		http.Redirect(w, r, "/", http.StatusSeeOther)
		return
	}
	servePage(w, "web/login.html")
}
func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	name := strings.TrimPrefix(r.URL.Path, "/static/")
	if strings.Contains(name, "..") {
		http.NotFound(w, r)
		return
	}
	b, e := webFS.ReadFile("web/" + name)
	if e != nil {
		http.NotFound(w, r)
		return
	}
	// Revalidate every time: a browser or Cloudflare holding an old app.js
	// next to a new index.html breaks every button on the page.
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("ETag", `"`+assetVersion(name)+`"`)
	if r.Header.Get("If-None-Match") == `"`+assetVersion(name)+`"` {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	if strings.HasSuffix(name, ".css") {
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	} else if strings.HasSuffix(name, ".js") {
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	}
	w.Write(b)
}
func (s *Server) health(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"ok": true, "service": "podploy", "version": Version, "time": time.Now().UTC()})
}
func (s *Server) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.session(r); !ok {
			writeError(w, 401, "authentication required")
			return
		}
		if r.Method != "GET" && r.Method != "HEAD" && r.Method != "OPTIONS" {
			c1, _ := r.Cookie("podploy_csrf")
			token := r.Header.Get("X-CSRF-Token")
			if c1 == nil || token == "" || !constantEqual(c1.Value, token) {
				writeError(w, 403, "CSRF token missing or invalid")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

type Session struct {
	Username string
	UserID   int64
	CSRF     string
}

func (s *Server) session(r *http.Request) (Session, bool) {
	c, e := r.Cookie("podploy_session")
	if e != nil || c.Value == "" {
		return Session{}, false
	}
	rows, e := s.DB.Query(`SELECT u.id,u.username,se.csrf_token,se.expires_at FROM sessions se JOIN users u ON u.id=se.user_id WHERE se.token_hash=?`, security.TokenHash(c.Value))
	if e != nil || len(rows) == 0 {
		return Session{}, false
	}
	expiry, e := time.Parse(time.RFC3339, str(rows[0]["expires_at"]))
	if e != nil || time.Now().After(expiry) {
		_, _ = s.DB.Exec(`DELETE FROM sessions WHERE token_hash=?`, security.TokenHash(c.Value))
		return Session{}, false
	}
	return Session{Username: str(rows[0]["username"]), UserID: iv(rows[0]["id"]), CSRF: str(rows[0]["csrf_token"])}, true
}
func (s *Server) loginKey(r *http.Request) string {
	remote := r.RemoteAddr
	host, _, err := net.SplitHostPort(remote)
	if err == nil {
		remote = host
	}
	if ip := net.ParseIP(remote); ip != nil && ip.IsLoopback() {
		if forwarded := strings.TrimSpace(r.Header.Get("CF-Connecting-IP")); net.ParseIP(forwarded) != nil {
			return forwarded
		}
	}
	if ip := net.ParseIP(remote); ip != nil {
		return ip.String()
	}
	return "unknown"
}
func (s *Server) loginAllowed(key string) bool {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	a := s.loginAttempts[key]
	now := time.Now()
	if len(s.loginAttempts) > 2048 {
		for ip, entry := range s.loginAttempts {
			if now.Sub(entry.WindowStart) > 30*time.Minute && now.After(entry.BlockedUntil) {
				delete(s.loginAttempts, ip)
			}
		}
	}
	if now.Before(a.BlockedUntil) {
		return false
	}
	if a.WindowStart.IsZero() || now.Sub(a.WindowStart) > 15*time.Minute {
		a = loginAttempt{WindowStart: now}
	}
	s.loginAttempts[key] = a
	return true
}
func (s *Server) loginFailed(key string) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	a := s.loginAttempts[key]
	now := time.Now()
	if a.WindowStart.IsZero() || now.Sub(a.WindowStart) > 15*time.Minute {
		a = loginAttempt{WindowStart: now}
	}
	a.Count++
	if a.Count >= 8 {
		a.BlockedUntil = now.Add(15 * time.Minute)
	}
	s.loginAttempts[key] = a
}
func (s *Server) loginSucceeded(key string) {
	s.loginMu.Lock()
	delete(s.loginAttempts, key)
	s.loginMu.Unlock()
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	loginKey := s.loginKey(r)
	if !s.loginAllowed(loginKey) {
		writeError(w, 429, "too many login attempts; try again in 15 minutes")
		return
	}
	var in struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	rows, e := s.DB.Query(`SELECT id,password_hash FROM users WHERE username=?`, in.Username)
	if e != nil || len(rows) == 0 || !security.VerifyPassword(str(rows[0]["password_hash"]), in.Password) {
		s.loginFailed(loginKey)
		writeError(w, 401, "invalid username or password")
		return
	}
	s.loginSucceeded(loginKey)
	// Remove one-time bootstrap credentials as soon as the first successful
	// administrator login occurs. The database hash remains authoritative.
	_ = os.Remove(filepath.Join(s.Cfg.ConfigDir, "bootstrap-admin.txt"))
	token, e := security.RandomToken(48)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	csrf, e := security.RandomToken(24)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	expiry := time.Now().Add(time.Duration(s.Cfg.SessionHours) * time.Hour).UTC().Format(time.RFC3339)
	_, e = s.DB.Exec(`INSERT INTO sessions(token_hash,user_id,csrf_token,expires_at,created_at) VALUES(?,?,?,?,?)`, security.TokenHash(token), iv(rows[0]["id"]), csrf, expiry, now())
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	secure := s.Cfg.CookieSecure
	http.SetCookie(w, &http.Cookie{Name: "podploy_session", Value: token, Path: "/", HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode, MaxAge: s.Cfg.SessionHours * 3600})
	http.SetCookie(w, &http.Cookie{Name: "podploy_csrf", Value: csrf, Path: "/", HttpOnly: false, Secure: secure, SameSite: http.SameSiteLaxMode, MaxAge: s.Cfg.SessionHours * 3600})
	s.auditEvent(in.Username, "login", "session", "successful login")
	writeJSON(w, 200, map[string]any{"ok": true, "username": in.Username, "csrf": csrf})
}
func (s *Server) logout(w http.ResponseWriter, r *http.Request) {
	c, _ := r.Cookie("podploy_session")
	if c != nil {
		_, _ = s.DB.Exec(`DELETE FROM sessions WHERE token_hash=?`, security.TokenHash(c.Value))
	}
	for _, name := range []string{"podploy_session", "podploy_csrf"} {
		http.SetCookie(w, &http.Cookie{Name: name, Value: "", Path: "/", MaxAge: -1, HttpOnly: name == "podploy_session", Secure: s.Cfg.CookieSecure, SameSite: http.SameSiteLaxMode})
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) me(w http.ResponseWriter, r *http.Request) {
	v, _ := s.session(r)
	host, _ := os.Hostname()
	writeJSON(w, 200, map[string]any{"username": v.Username, "csrf": v.CSRF, "hostname": host, "version": Version})
}
func (s *Server) changePassword(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Current string `json:"current"`
		New     string `json:"new"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	sess, _ := s.session(r)
	rows, e := s.DB.Query(`SELECT password_hash FROM users WHERE id=?`, sess.UserID)
	if e != nil || len(rows) == 0 || !security.VerifyPassword(str(rows[0]["password_hash"]), in.Current) {
		writeError(w, 400, "current password is incorrect")
		return
	}
	h, e := security.HashPassword(in.New)
	if e != nil {
		writeError(w, 400, e.Error())
		return
	}
	_, e = s.DB.Exec(`UPDATE users SET password_hash=? WHERE id=?`, h, sess.UserID)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	_, _ = s.DB.Exec(`DELETE FROM sessions WHERE user_id=?`, sess.UserID)
	s.auditEvent(sess.Username, "password.change", "user", "password changed; all sessions revoked")
	writeJSON(w, 200, map[string]any{"ok": true, "message": "Password changed; sign in again"})
}
func (s *Server) auditEvent(actor, action, target, details string) {
	_, _ = s.DB.Exec(`INSERT INTO audit_events(actor,action,target,details,created_at) VALUES(?,?,?,?,?)`, actor, action, target, details, now())
}
func now() string { return time.Now().UTC().Format(time.RFC3339) }
func str(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}
func iv(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	}
	return 0
}
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg})
}
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) bool {
	r.Body = http.MaxBytesReader(w, r.Body, 2<<20)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if e := dec.Decode(dst); e != nil {
		writeError(w, 400, "invalid JSON: "+e.Error())
		return false
	}
	return true
}
func constantEqual(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	var x byte
	for i := range a {
		x |= a[i] ^ b[i]
	}
	return x == 0
}
func BootstrapAdmin(db *store.DB, cfg config.Config) error {
	rows, err := db.Query(`SELECT COUNT(*) AS n FROM users`)
	if err != nil {
		return err
	}
	if len(rows) > 0 && iv(rows[0]["n"]) > 0 {
		return nil
	}
	password := cfg.AdminPassword
	if password == "" {
		password, err = security.RandomToken(18)
		if err != nil {
			return err
		}
		path := filepath.Join(cfg.ConfigDir, "bootstrap-admin.txt")
		if err = os.WriteFile(path, []byte("Username: "+cfg.AdminUser+"\nPassword: "+password+"\nDelete this file after first login.\n"), 0600); err != nil {
			return err
		}
		log.Printf("Initial Podploy admin credentials written to %s", path)
	}
	hash, err := security.HashPassword(password)
	if err != nil {
		return err
	}
	_, err = db.Exec(`INSERT INTO users(username,password_hash,created_at) VALUES(?,?,?)`, cfg.AdminUser, hash, time.Now().UTC().Format(time.RFC3339))
	return err
}
func EnsureDataDirs(cfg config.Config) error {
	for _, p := range []string{cfg.DataDir, filepath.Join(cfg.DataDir, "apps"), filepath.Join(cfg.DataDir, "work"), filepath.Join(cfg.DataDir, "backups"), filepath.Join(cfg.DataDir, "edge"), cfg.ConfigDir} {
		if err := os.MkdirAll(p, 0700); err != nil {
			return err
		}
	}
	return nil
}
