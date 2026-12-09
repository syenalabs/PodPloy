package httpui

import (
	"context"
	"crypto/hmac"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/syenalabs/podploy/internal/gitauth"
	"github.com/syenalabs/podploy/internal/security"
)

// "Connect GitHub" uses the GitHub App manifest flow: PodPloy hands GitHub a
// manifest, GitHub creates a private App owned by the user (or org), redirects
// back with a one-time code that PodPloy exchanges for the App's credentials,
// and then sends the user on to install the App on the repositories they pick.
// "Connect Gitea" is a standard OAuth2 authorization-code flow against an
// OAuth2 application the user registers in Gitea.

const connectStateTTL = time.Hour

func (s *Server) gitRoutes() {
	m := s.Mux
	m.Handle("GET /api/git/connections", s.auth(http.HandlerFunc(s.gitConnections)))
	m.Handle("DELETE /api/git/connections/{id}", s.auth(http.HandlerFunc(s.gitConnectionRemove)))
	m.Handle("GET /api/git/connections/{id}/repos", s.auth(http.HandlerFunc(s.gitConnectionRepos)))
	m.Handle("POST /api/git/connections/{id}/repos", s.auth(http.HandlerFunc(s.gitConnectionImport)))
	m.Handle("POST /api/git/github/start", s.auth(http.HandlerFunc(s.githubConnectStart)))
	m.Handle("POST /api/git/gitea/start", s.auth(http.HandlerFunc(s.giteaConnectStart)))
	// Browser redirects back from the provider: session cookie (SameSite=Lax)
	// is sent on these top-level GETs; the one-time state ties them to a start.
	m.HandleFunc("GET /git/github/callback", s.githubConnectCallback)
	m.HandleFunc("GET /git/github/setup", s.githubConnectSetup)
	m.HandleFunc("GET /git/gitea/callback", s.giteaConnectCallback)
	m.HandleFunc("POST /webhooks/github-app/{id}", s.githubAppWebhook)
}

// publicBaseURL is the URL the browser (and, for webhooks, the provider) uses
// to reach this dashboard. PODPLOY_PUBLIC_URL wins; otherwise it is derived
// from the current request.
func (s *Server) publicBaseURL(r *http.Request) string {
	if v := strings.TrimRight(strings.TrimSpace(s.Cfg.PublicURL), "/"); v != "" {
		return v
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}
	host := r.Host
	if admin, _ := s.getSetting("admin_domain"); admin != "" && strings.EqualFold(hostOnly(host), admin) {
		scheme = "https" // served through Caddy / Cloudflare on the admin domain
	}
	return scheme + "://" + host
}

func hostOnly(h string) string {
	if x, _, err := net.SplitHostPort(h); err == nil {
		return x
	}
	return h
}

// internetReachable reports whether a provider on the internet could plausibly
// deliver webhooks to baseURL (not localhost or a private address).
func internetReachable(baseURL string) bool {
	u, err := url.Parse(baseURL)
	if err != nil || u.Host == "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || strings.HasSuffix(h, ".local") || strings.HasSuffix(h, ".internal") || !strings.Contains(h, ".") && net.ParseIP(h) == nil {
		return false
	}
	if ip := net.ParseIP(h); ip != nil {
		return !(ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsUnspecified())
	}
	return true
}

func (s *Server) gitConnections(w http.ResponseWriter, r *http.Request) {
	rows, err := s.DB.Query(`SELECT c.id,c.provider,c.status,c.name,c.base_url,c.app_slug,c.html_url,c.account_login,c.created_at,(SELECT COUNT(*) FROM repositories r WHERE r.connection_id=c.id) AS repo_count FROM git_connections c ORDER BY c.id DESC`)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	for _, x := range rows {
		if str(x["provider"]) == "github" && str(x["status"]) == "active" {
			x["install_url"] = gitauth.GitHubInstallURL(&gitauth.Connection{HTMLURL: str(x["html_url"]), AppSlug: str(x["app_slug"])})
		}
	}
	base := s.publicBaseURL(r)
	writeJSON(w, 200, map[string]any{
		"connections":        rows,
		"base_url":           base,
		"webhooks_reachable": internetReachable(base),
		"gitea_redirect_uri": base + "/git/gitea/callback",
		"public_url_set":     strings.TrimSpace(s.Cfg.PublicURL) != "",
	})
}

func (s *Server) newPendingConnection(provider string, extra map[string]string) (int64, string, error) {
	state, err := security.RandomToken(24)
	if err != nil {
		return 0, "", err
	}
	cols := []string{"provider", "status", "oauth_state", "state_expires_at", "created_at"}
	vals := []any{provider, "pending", state, time.Now().Add(connectStateTTL).UTC().Format(time.RFC3339), now()}
	for _, k := range []string{"base_url", "client_id", "client_secret_enc", "name"} {
		if v, ok := extra[k]; ok {
			cols = append(cols, k)
			vals = append(vals, v)
		}
	}
	marks := strings.TrimSuffix(strings.Repeat("?,", len(cols)), ",")
	id, err := s.DB.Exec(`INSERT INTO git_connections(`+strings.Join(cols, ",")+`) VALUES(`+marks+`)`, vals...)
	// Drop earlier attempts of the same provider that were never finished.
	if err == nil {
		_, _ = s.DB.Exec(`DELETE FROM git_connections WHERE status='pending' AND provider=? AND id!=?`, provider, id)
	}
	return id, state, err
}

func (s *Server) githubConnectStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Org string `json:"org"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	in.Org = strings.TrimSpace(in.Org)
	if in.Org != "" && !githubLoginOK(in.Org) {
		writeError(w, 400, "invalid GitHub organization name")
		return
	}
	host, _ := os.Hostname()
	suffix, _ := security.RandomToken(3)
	name := "podploy-" + slugify(host)
	if len(name) > 28 {
		name = name[:28]
	}
	name = strings.Trim(name, "-") + "-" + strings.ToLower(strings.NewReplacer("_", "x", "-", "x").Replace(suffix))
	id, state, err := s.newPendingConnection("github", map[string]string{"name": name})
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	base := s.publicBaseURL(r)
	hook := ""
	if internetReachable(base) {
		hook = base + "/webhooks/github-app/" + strconv.FormatInt(id, 10)
	}
	manifest, _ := json.Marshal(gitauth.GitHubManifest(name, base, hook))
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "git.github.connect_start", strconv.FormatInt(id, 10), "GitHub App manifest flow started")
	writeJSON(w, 200, map[string]any{"action": gitauth.GitHubManifestAction(in.Org, state), "manifest": string(manifest), "webhooks": hook != ""})
}

func githubLoginOK(v string) bool {
	if len(v) > 39 {
		return false
	}
	for _, c := range v {
		if !(c == '-' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return false
		}
	}
	return true
}

func (s *Server) connectDone(w http.ResponseWriter, r *http.Request, msg string, failed bool) {
	q := url.Values{}
	if failed {
		q.Set("git_error", msg)
	} else {
		q.Set("git_ok", msg)
	}
	http.Redirect(w, r, "/?"+q.Encode()+"#repositories", http.StatusSeeOther)
}

func (s *Server) requireBrowserSession(w http.ResponseWriter, r *http.Request) (Session, bool) {
	sess, ok := s.session(r)
	if !ok {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
	}
	return sess, ok
}

func (s *Server) githubConnectCallback(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.requireBrowserSession(w, r)
	if !ok {
		return
	}
	c, err := s.Git.ConnectionByState("github", r.URL.Query().Get("state"))
	if err != nil {
		s.connectDone(w, r, err.Error(), true)
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		s.connectDone(w, r, "GitHub did not return a code", true)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.Git.CompleteGitHubManifest(ctx, c, code); err != nil {
		s.connectDone(w, r, "GitHub App creation failed: "+err.Error(), true)
		return
	}
	c, err = s.Git.Connection(c.ID)
	if err != nil {
		s.connectDone(w, r, err.Error(), true)
		return
	}
	s.auditEvent(sess.Username, "git.github.connected", strconv.FormatInt(c.ID, 10), "GitHub App "+c.AppSlug+" created")
	// Next: let the user install the App on the repositories they choose.
	http.Redirect(w, r, gitauth.GitHubInstallURL(c), http.StatusSeeOther)
}

// githubConnectSetup is the App's "Setup URL": GitHub sends the user here after
// installing or changing the installation. Installations are always read back
// from GitHub with the App's own credentials, so nothing in the query is trusted.
func (s *Server) githubConnectSetup(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.requireBrowserSession(w, r); !ok {
		return
	}
	s.connectDone(w, r, "GitHub App installed. Pick a repository to import.", false)
}

func (s *Server) giteaConnectStart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		BaseURL      string `json:"base_url"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	in.BaseURL = strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	if !validHTTPRepo(in.BaseURL) {
		writeError(w, 400, "Gitea URL must be http(s)://host[/path] without credentials")
		return
	}
	in.ClientID, in.ClientSecret = strings.TrimSpace(in.ClientID), strings.TrimSpace(in.ClientSecret)
	if in.ClientID == "" || in.ClientSecret == "" {
		writeError(w, 400, "client ID and client secret are required")
		return
	}
	secret, err := security.Encrypt(s.Key, in.ClientSecret)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	u, _ := url.Parse(in.BaseURL)
	id, state, err := s.newPendingConnection("gitea", map[string]string{"base_url": in.BaseURL, "client_id": in.ClientID, "client_secret_enc": secret, "name": u.Host})
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	c := &gitauth.Connection{ID: id, BaseURL: in.BaseURL, ClientID: in.ClientID}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "git.gitea.connect_start", strconv.FormatInt(id, 10), in.BaseURL)
	writeJSON(w, 200, map[string]any{"authorize_url": gitauth.GiteaAuthorizeURL(c, s.publicBaseURL(r)+"/git/gitea/callback", state)})
}

func (s *Server) giteaConnectCallback(w http.ResponseWriter, r *http.Request) {
	sess, ok := s.requireBrowserSession(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	c, err := s.Git.ConnectionByState("gitea", q.Get("state"))
	if err != nil {
		s.connectDone(w, r, err.Error(), true)
		return
	}
	if e := q.Get("error"); e != "" {
		_, _ = s.DB.Exec(`DELETE FROM git_connections WHERE id=? AND status='pending'`, c.ID)
		s.connectDone(w, r, "Gitea authorization was not granted: "+e, true)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	if err := s.Git.CompleteGiteaOAuth(ctx, c, q.Get("code"), s.publicBaseURL(r)+"/git/gitea/callback"); err != nil {
		s.connectDone(w, r, "Gitea authorization failed: "+err.Error(), true)
		return
	}
	s.auditEvent(sess.Username, "git.gitea.connected", strconv.FormatInt(c.ID, 10), c.BaseURL)
	s.connectDone(w, r, "Gitea connected. Pick a repository to import.", false)
}

func (s *Server) gitConnectionRemove(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	used, err := s.DB.Query(`SELECT COUNT(*) AS n FROM repositories WHERE connection_id=?`, id)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if len(used) > 0 && iv(used[0]["n"]) > 0 {
		writeError(w, 409, "remove the Git sources that use this connection first")
		return
	}
	n, err := s.DB.Exec(`DELETE FROM git_connections WHERE id=?`, id)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if n == 0 {
		writeError(w, 404, "connection not found")
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "git.connection.remove", strconv.FormatInt(id, 10), "")
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) activeConnection(w http.ResponseWriter, r *http.Request) (*gitauth.Connection, bool) {
	c, err := s.Git.Connection(pathID(r.PathValue("id")))
	if err != nil {
		writeError(w, 404, err.Error())
		return nil, false
	}
	if c.Status != "active" {
		writeError(w, 409, "this connection was not finished; remove it and connect again")
		return nil, false
	}
	return c, true
}

func (s *Server) gitConnectionRepos(w http.ResponseWriter, r *http.Request) {
	c, ok := s.activeConnection(w, r)
	if !ok {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	var repos []gitauth.RepoInfo
	var err error
	if c.Provider == "github" {
		repos, err = s.Git.GitHubRepos(ctx, c)
	} else {
		repos, err = s.Git.GiteaRepos(ctx, c)
	}
	if err != nil {
		writeError(w, 502, err.Error())
		return
	}
	if repos == nil {
		repos = []gitauth.RepoInfo{}
	}
	writeJSON(w, 200, repos)
}

func (s *Server) gitConnectionImport(w http.ResponseWriter, r *http.Request) {
	c, ok := s.activeConnection(w, r)
	if !ok {
		return
	}
	var in struct {
		FullName      string `json:"full_name"`
		Name          string `json:"name"`
		DefaultBranch string `json:"default_branch"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 45*time.Second)
	defer cancel()
	// Re-read the repo from the provider instead of trusting client-supplied
	// clone URLs or installation IDs.
	var repos []gitauth.RepoInfo
	var err error
	if c.Provider == "github" {
		repos, err = s.Git.GitHubRepos(ctx, c)
	} else {
		repos, err = s.Git.GiteaRepos(ctx, c)
	}
	if err != nil {
		writeError(w, 502, err.Error())
		return
	}
	var repo *gitauth.RepoInfo
	for i := range repos {
		if strings.EqualFold(repos[i].FullName, in.FullName) {
			repo = &repos[i]
			break
		}
	}
	if repo == nil {
		writeError(w, 404, "repository is not accessible through this connection")
		return
	}
	if !validHTTPRepo(repo.CloneURL) {
		writeError(w, 400, "provider returned an unsupported clone URL")
		return
	}
	// Importing the same repository twice reuses the first import.
	if existing, _ := s.DB.Query(`SELECT id FROM repositories WHERE connection_id=? AND lower(full_name)=lower(?)`, c.ID, repo.FullName); len(existing) > 0 {
		writeJSON(w, 200, map[string]any{"id": existing[0]["id"], "existing": true, "default_branch": repo.DefaultBranch})
		return
	}
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = repo.FullName
	}
	if len(name) > 100 {
		name = name[:100]
	}
	branch := strings.TrimSpace(in.DefaultBranch)
	if branch == "" {
		branch = repo.DefaultBranch
	}
	if branch == "" {
		branch = "main"
	}
	if !branchNameOK(branch) {
		writeError(w, 400, "invalid default branch")
		return
	}
	authType, secretEnc, warning := gitauth.AuthGitHubApp, "", ""
	if c.Provider == "gitea" {
		authType = gitauth.AuthGiteaOAuth
	}
	var hookSecret string
	if c.Provider == "gitea" {
		hookSecret, _ = security.RandomToken(32)
		if secretEnc, err = security.Encrypt(s.Key, hookSecret); err != nil {
			writeError(w, 500, err.Error())
			return
		}
	}
	id, err := s.DB.Exec(`INSERT INTO repositories(name,provider,clone_url,default_branch,username,token_enc,webhook_secret_enc,created_at,auth_type,connection_id,installation_id,full_name) VALUES(?,?,?,?,?,?,?,?,?,?,?,?)`,
		name, c.Provider, repo.CloneURL, branch, "", "", secretEnc, now(), authType, c.ID, repo.InstallationID, repo.FullName)
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	if c.Provider == "gitea" {
		hookURL := fmt.Sprintf("%s/webhooks/gitea/%d", s.publicBaseURL(r), id)
		if err := s.Git.GiteaCreateHook(ctx, c, repo.FullName, hookURL, hookSecret); err != nil {
			warning = "Repository added, but the push webhook could not be created (" + err.Error() + "). Deploy manually or set PODPLOY_PUBLIC_URL to a URL Gitea can reach and re-import."
		}
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "repository.import", strconv.FormatInt(id, 10), c.Provider+" "+repo.FullName)
	writeJSON(w, 201, map[string]any{"id": id, "warning": warning, "default_branch": branch})
}

// githubAppWebhook receives push events for every repository the App is
// installed on, verified with the App's webhook secret.
func (s *Server) githubAppWebhook(w http.ResponseWriter, r *http.Request) {
	c, err := s.Git.Connection(pathID(r.PathValue("id")))
	if err != nil || c.Provider != "github" || c.WebhookSecret == "" {
		writeError(w, 404, "connection not found")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil {
		writeError(w, 413, "webhook payload too large")
		return
	}
	sig := strings.TrimPrefix(r.Header.Get("X-Hub-Signature-256"), "sha256=")
	expected, _ := hex.DecodeString(security.HMACSHA256(c.WebhookSecret, body))
	provided, _ := hex.DecodeString(sig)
	if len(provided) == 0 || !hmac.Equal(expected, provided) {
		writeError(w, 401, "invalid webhook signature")
		return
	}
	if r.Header.Get("X-GitHub-Event") != "push" {
		writeJSON(w, 202, map[string]any{"ok": true, "ignored": true, "reason": "event is not push"})
		return
	}
	var p pushPayload
	if err := json.Unmarshal(body, &p); err != nil {
		writeError(w, 400, "invalid webhook JSON")
		return
	}
	repos, err := s.DB.Query(`SELECT id FROM repositories WHERE connection_id=? AND lower(full_name)=lower(?)`, c.ID, p.Repository.FullName)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	queued, waiting := 0, 0
	if len(repos) == 0 {
		writeJSON(w, 202, map[string]any{"ok": true, "ignored": true, "reason": "repository not imported in PodPloy"})
		return
	}
	for _, x := range repos {
		q, wa, ignored := s.triggerPush(iv(x["id"]), "github", p)
		if ignored != "" {
			writeJSON(w, 202, map[string]any{"ok": true, "ignored": true, "reason": ignored})
			return
		}
		queued += q
		waiting += wa
	}
	writeJSON(w, 202, map[string]any{"ok": true, "queued": queued, "waiting_approval": waiting, "commit": p.After})
}
