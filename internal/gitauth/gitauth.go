// Package gitauth resolves Git credentials for repositories and talks to the
// GitHub and Gitea APIs for the "Connect" (GitHub App manifest / Gitea OAuth2)
// flows. Repositories can authenticate in three ways:
//
//   - auth_type "token":       a static username + access token (legacy/manual)
//   - auth_type "github_app":  a short-lived GitHub App installation token
//   - auth_type "gitea_oauth": a Gitea OAuth2 access token, refreshed as needed
package gitauth

import (
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/syenalabs/podploy/internal/security"
	"github.com/syenalabs/podploy/internal/store"
)

const (
	AuthToken      = "token"
	AuthGitHubApp  = "github_app"
	AuthGiteaOAuth = "gitea_oauth"
)

// GitHubAPI and GitHubWeb can be overridden in tests.
var (
	GitHubAPI = "https://api.github.com"
	GitHubWeb = "https://github.com"
)

type Service struct {
	DB   *store.DB
	Key  []byte
	HTTP *http.Client

	mu        sync.Mutex
	instCache map[int64]cachedToken // installation id -> token
	refreshMu sync.Mutex
}

type cachedToken struct {
	Token   string
	Expires time.Time
}

func New(db *store.DB, key []byte) *Service {
	return &Service{DB: db, Key: key, HTTP: &http.Client{Timeout: 20 * time.Second}, instCache: map[int64]cachedToken{}}
}

// Connection is a stored provider connection (one GitHub App or one Gitea OAuth app).
type Connection struct {
	ID            int64
	Provider      string
	Status        string
	Name          string
	BaseURL       string
	AppID         int64
	AppSlug       string
	HTMLURL       string
	ClientID      string
	ClientSecret  string
	PrivateKey    string
	WebhookSecret string
	AccessToken   string
	RefreshToken  string
	TokenExpires  time.Time
	AccountLogin  string
	OAuthState    string
	StateExpires  time.Time
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	default:
		return fmt.Sprint(x)
	}
}
func iv(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int:
		return int64(x)
	case float64:
		return int64(x)
	default:
		n, _ := strconv.ParseInt(str(v), 10, 64)
		return n
	}
}

func (s *Service) dec(v any) string {
	out, err := security.Decrypt(s.Key, str(v))
	if err != nil {
		return ""
	}
	return out
}
func (s *Service) enc(v string) (string, error) { return security.Encrypt(s.Key, v) }

func (s *Service) Connection(id int64) (*Connection, error) {
	rows, err := s.DB.Query(`SELECT * FROM git_connections WHERE id=?`, id)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("git connection not found")
	}
	r := rows[0]
	c := &Connection{ID: iv(r["id"]), Provider: str(r["provider"]), Status: str(r["status"]), Name: str(r["name"]), BaseURL: str(r["base_url"]), AppID: iv(r["app_id"]), AppSlug: str(r["app_slug"]), HTMLURL: str(r["html_url"]), ClientID: str(r["client_id"]), AccountLogin: str(r["account_login"]), OAuthState: str(r["oauth_state"])}
	c.ClientSecret = s.dec(r["client_secret_enc"])
	c.PrivateKey = s.dec(r["private_key_enc"])
	c.WebhookSecret = s.dec(r["webhook_secret_enc"])
	c.AccessToken = s.dec(r["access_token_enc"])
	c.RefreshToken = s.dec(r["refresh_token_enc"])
	c.TokenExpires, _ = time.Parse(time.RFC3339, str(r["token_expires_at"]))
	c.StateExpires, _ = time.Parse(time.RFC3339, str(r["state_expires_at"]))
	return c, nil
}

// ConnectionByState finds a pending connection by its one-time OAuth/manifest
// state and clears the state so it cannot be replayed.
func (s *Service) ConnectionByState(provider, state string) (*Connection, error) {
	if len(state) < 16 {
		return nil, errors.New("missing or invalid state")
	}
	rows, err := s.DB.Query(`SELECT id FROM git_connections WHERE provider=? AND oauth_state=?`, provider, state)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, errors.New("unknown or already used state; start the connection again")
	}
	c, err := s.Connection(iv(rows[0]["id"]))
	if err != nil {
		return nil, err
	}
	if _, err := s.DB.Exec(`UPDATE git_connections SET oauth_state='', state_expires_at='' WHERE id=?`, c.ID); err != nil {
		return nil, err
	}
	if time.Now().After(c.StateExpires) {
		return nil, errors.New("connection request expired; start again")
	}
	return c, nil
}

// RepoCredentials returns the HTTP basic-auth username and password to use for
// git operations on a repository. An empty token means anonymous access.
func (s *Service) RepoCredentials(ctx context.Context, repoID int64) (string, string, error) {
	rows, err := s.DB.Query(`SELECT provider,username,token_enc,auth_type,connection_id,installation_id FROM repositories WHERE id=?`, repoID)
	if err != nil {
		return "", "", err
	}
	if len(rows) == 0 {
		return "", "", errors.New("repository not found")
	}
	r := rows[0]
	switch str(r["auth_type"]) {
	case AuthGitHubApp:
		c, err := s.Connection(iv(r["connection_id"]))
		if err != nil {
			return "", "", err
		}
		tok, err := s.InstallationToken(ctx, c, iv(r["installation_id"]))
		if err != nil {
			return "", "", fmt.Errorf("github app token: %w", err)
		}
		return "x-access-token", tok, nil
	case AuthGiteaOAuth:
		c, err := s.Connection(iv(r["connection_id"]))
		if err != nil {
			return "", "", err
		}
		tok, err := s.GiteaAccessToken(ctx, c)
		if err != nil {
			return "", "", fmt.Errorf("gitea oauth token: %w", err)
		}
		return "oauth2", tok, nil
	default:
		token, err := security.Decrypt(s.Key, str(r["token_enc"]))
		if err != nil {
			return "", "", fmt.Errorf("cannot decrypt repository credential: %w", err)
		}
		user := str(r["username"])
		if token != "" && user == "" {
			if str(r["provider"]) == "github" {
				user = "x-access-token"
			} else {
				user = "git"
			}
		}
		return user, token, nil
	}
}

// ---------------------------------------------------------------- HTTP helper

func (s *Service) doJSON(ctx context.Context, method, u string, header map[string]string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "podploy")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	res, err := s.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode >= 300 {
		msg := strings.TrimSpace(string(data))
		var e struct {
			Message string `json:"message"`
			Error   string `json:"error"`
			Desc    string `json:"error_description"`
		}
		if json.Unmarshal(data, &e) == nil {
			if m := strings.TrimSpace(e.Message + " " + e.Error + " " + e.Desc); m != "" {
				msg = m
			}
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return fmt.Errorf("%s %s: HTTP %d: %s", method, redactURL(u), res.StatusCode, msg)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(data, out)
}

func redactURL(u string) string {
	p, err := url.Parse(u)
	if err != nil {
		return "request"
	}
	p.RawQuery = ""
	return p.String()
}

// RepoInfo is a repository offered for import from a connection.
type RepoInfo struct {
	FullName       string `json:"full_name"`
	CloneURL       string `json:"clone_url"`
	DefaultBranch  string `json:"default_branch"`
	Private        bool   `json:"private"`
	InstallationID int64  `json:"installation_id,omitempty"`
}

// ------------------------------------------------------------------- GitHub

// GitHubManifest builds the GitHub App manifest. hookURL may be empty when the
// dashboard is not reachable from the internet; webhooks are then left off.
func GitHubManifest(name, baseURL, hookURL string) map[string]any {
	m := map[string]any{
		"name":                name,
		"url":                 baseURL,
		"redirect_url":        baseURL + "/git/github/callback",
		"setup_url":           baseURL + "/git/github/setup",
		"setup_on_update":     true,
		"public":              false,
		"default_permissions": map[string]string{"contents": "read", "metadata": "read"},
	}
	if hookURL != "" {
		m["hook_attributes"] = map[string]any{"url": hookURL, "active": true}
		m["default_events"] = []string{"push"}
	}
	return m
}

// GitHubManifestAction is where the browser must POST the manifest form.
func GitHubManifestAction(org, state string) string {
	q := "?state=" + url.QueryEscape(state)
	if org != "" {
		return GitHubWeb + "/organizations/" + url.PathEscape(org) + "/settings/apps/new" + q
	}
	return GitHubWeb + "/settings/apps/new" + q
}

// CompleteGitHubManifest exchanges the temporary manifest code for the App's
// credentials and stores them on the pending connection.
func (s *Service) CompleteGitHubManifest(ctx context.Context, c *Connection, code string) error {
	var out struct {
		ID            int64  `json:"id"`
		Slug          string `json:"slug"`
		Name          string `json:"name"`
		HTMLURL       string `json:"html_url"`
		ClientID      string `json:"client_id"`
		ClientSecret  string `json:"client_secret"`
		WebhookSecret string `json:"webhook_secret"`
		PEM           string `json:"pem"`
		Owner         struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	if err := s.doJSON(ctx, "POST", GitHubAPI+"/app-manifests/"+url.PathEscape(code)+"/conversions", nil, nil, &out); err != nil {
		return err
	}
	if out.ID == 0 || out.PEM == "" {
		return errors.New("github did not return app credentials")
	}
	cs, err := s.enc(out.ClientSecret)
	if err != nil {
		return err
	}
	pk, err := s.enc(out.PEM)
	if err != nil {
		return err
	}
	ws, err := s.enc(out.WebhookSecret)
	if err != nil {
		return err
	}
	_, err = s.DB.Exec(`UPDATE git_connections SET status='active', name=?, app_id=?, app_slug=?, html_url=?, client_id=?, client_secret_enc=?, private_key_enc=?, webhook_secret_enc=?, account_login=? WHERE id=?`,
		out.Name, out.ID, out.Slug, out.HTMLURL, out.ClientID, cs, pk, ws, out.Owner.Login, c.ID)
	return err
}

// GitHubInstallURL is where the user installs the App on accounts/repos.
func GitHubInstallURL(c *Connection) string {
	if c.HTMLURL != "" {
		return c.HTMLURL + "/installations/new"
	}
	return GitHubWeb + "/apps/" + url.PathEscape(c.AppSlug) + "/installations/new"
}

// AppJWT signs a short-lived RS256 JWT that authenticates as the GitHub App.
func AppJWT(appID int64, pemKey string, now time.Time) (string, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil {
		return "", errors.New("invalid github app private key")
	}
	var key *rsa.PrivateKey
	if k, err := x509.ParsePKCS1PrivateKey(block.Bytes); err == nil {
		key = k
	} else if k8, err8 := x509.ParsePKCS8PrivateKey(block.Bytes); err8 == nil {
		rk, ok := k8.(*rsa.PrivateKey)
		if !ok {
			return "", errors.New("github app private key is not RSA")
		}
		key = rk
	} else {
		return "", fmt.Errorf("parse github app private key: %w", err)
	}
	b64 := base64.RawURLEncoding
	header := b64.EncodeToString([]byte(`{"alg":"RS256","typ":"JWT"}`))
	claims, _ := json.Marshal(map[string]any{"iat": now.Add(-60 * time.Second).Unix(), "exp": now.Add(9 * time.Minute).Unix(), "iss": strconv.FormatInt(appID, 10)})
	signing := header + "." + b64.EncodeToString(claims)
	sum := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, sum[:])
	if err != nil {
		return "", err
	}
	return signing + "." + b64.EncodeToString(sig), nil
}

func (s *Service) appHeaders(c *Connection) (map[string]string, error) {
	jwt, err := AppJWT(c.AppID, c.PrivateKey, time.Now())
	if err != nil {
		return nil, err
	}
	return map[string]string{"Authorization": "Bearer " + jwt, "Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"}, nil
}

type Installation struct {
	ID      int64  `json:"id"`
	Account string `json:"account"`
}

func (s *Service) GitHubInstallations(ctx context.Context, c *Connection) ([]Installation, error) {
	h, err := s.appHeaders(c)
	if err != nil {
		return nil, err
	}
	var out []Installation
	for page := 1; page <= 10; page++ {
		var raw []struct {
			ID      int64 `json:"id"`
			Account struct {
				Login string `json:"login"`
			} `json:"account"`
		}
		if err := s.doJSON(ctx, "GET", fmt.Sprintf("%s/app/installations?per_page=100&page=%d", GitHubAPI, page), h, nil, &raw); err != nil {
			return nil, err
		}
		for _, x := range raw {
			out = append(out, Installation{ID: x.ID, Account: x.Account.Login})
		}
		if len(raw) < 100 {
			break
		}
	}
	return out, nil
}

// InstallationToken returns a cached or freshly minted installation token.
func (s *Service) InstallationToken(ctx context.Context, c *Connection, installationID int64) (string, error) {
	if installationID == 0 {
		return "", errors.New("repository has no GitHub App installation")
	}
	s.mu.Lock()
	if t, ok := s.instCache[installationID]; ok && time.Until(t.Expires) > 5*time.Minute {
		s.mu.Unlock()
		return t.Token, nil
	}
	s.mu.Unlock()
	h, err := s.appHeaders(c)
	if err != nil {
		return "", err
	}
	var out struct {
		Token     string    `json:"token"`
		ExpiresAt time.Time `json:"expires_at"`
	}
	if err := s.doJSON(ctx, "POST", fmt.Sprintf("%s/app/installations/%d/access_tokens", GitHubAPI, installationID), h, nil, &out); err != nil {
		return "", err
	}
	if out.Token == "" {
		return "", errors.New("github returned an empty installation token")
	}
	s.mu.Lock()
	s.instCache[installationID] = cachedToken{Token: out.Token, Expires: out.ExpiresAt}
	s.mu.Unlock()
	return out.Token, nil
}

func (s *Service) GitHubRepos(ctx context.Context, c *Connection) ([]RepoInfo, error) {
	insts, err := s.GitHubInstallations(ctx, c)
	if err != nil {
		return nil, err
	}
	var out []RepoInfo
	for _, inst := range insts {
		tok, err := s.InstallationToken(ctx, c, inst.ID)
		if err != nil {
			return nil, err
		}
		h := map[string]string{"Authorization": "Bearer " + tok, "Accept": "application/vnd.github+json", "X-GitHub-Api-Version": "2022-11-28"}
		for page := 1; page <= 20; page++ {
			var raw struct {
				Repositories []struct {
					FullName      string `json:"full_name"`
					CloneURL      string `json:"clone_url"`
					DefaultBranch string `json:"default_branch"`
					Private       bool   `json:"private"`
				} `json:"repositories"`
			}
			if err := s.doJSON(ctx, "GET", fmt.Sprintf("%s/installation/repositories?per_page=100&page=%d", GitHubAPI, page), h, nil, &raw); err != nil {
				return nil, err
			}
			for _, r := range raw.Repositories {
				out = append(out, RepoInfo{FullName: r.FullName, CloneURL: r.CloneURL, DefaultBranch: r.DefaultBranch, Private: r.Private, InstallationID: inst.ID})
			}
			if len(raw.Repositories) < 100 {
				break
			}
		}
	}
	return out, nil
}

// -------------------------------------------------------------------- Gitea

func GiteaAuthorizeURL(c *Connection, redirectURI, state string) string {
	q := url.Values{}
	q.Set("client_id", c.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("response_type", "code")
	q.Set("state", state)
	q.Set("scope", "read:user read:repository write:repository")
	return strings.TrimRight(c.BaseURL, "/") + "/login/oauth/authorize?" + q.Encode()
}

type oauthToken struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int64  `json:"expires_in"`
}

func (s *Service) saveGiteaToken(c *Connection, t oauthToken) error {
	if t.AccessToken == "" {
		return errors.New("gitea did not return an access token")
	}
	at, err := s.enc(t.AccessToken)
	if err != nil {
		return err
	}
	if t.RefreshToken == "" {
		t.RefreshToken = c.RefreshToken
	}
	rt, err := s.enc(t.RefreshToken)
	if err != nil {
		return err
	}
	exp := ""
	if t.ExpiresIn > 0 {
		exp = time.Now().Add(time.Duration(t.ExpiresIn) * time.Second).UTC().Format(time.RFC3339)
	}
	_, err = s.DB.Exec(`UPDATE git_connections SET access_token_enc=?, refresh_token_enc=?, token_expires_at=? WHERE id=?`, at, rt, exp, c.ID)
	c.AccessToken, c.RefreshToken = t.AccessToken, t.RefreshToken
	c.TokenExpires, _ = time.Parse(time.RFC3339, exp)
	return err
}

// CompleteGiteaOAuth exchanges the authorization code and activates the connection.
func (s *Service) CompleteGiteaOAuth(ctx context.Context, c *Connection, code, redirectURI string) error {
	var t oauthToken
	body := map[string]string{"client_id": c.ClientID, "client_secret": c.ClientSecret, "code": code, "grant_type": "authorization_code", "redirect_uri": redirectURI}
	if err := s.doJSON(ctx, "POST", strings.TrimRight(c.BaseURL, "/")+"/login/oauth/access_token", nil, body, &t); err != nil {
		return err
	}
	if err := s.saveGiteaToken(c, t); err != nil {
		return err
	}
	var user struct {
		Login string `json:"login"`
	}
	_ = s.doJSON(ctx, "GET", strings.TrimRight(c.BaseURL, "/")+"/api/v1/user", map[string]string{"Authorization": "Bearer " + t.AccessToken}, nil, &user)
	_, err := s.DB.Exec(`UPDATE git_connections SET status='active', account_login=? WHERE id=?`, user.Login, c.ID)
	return err
}

// GiteaAccessToken returns a valid access token, refreshing it when it is
// about to expire. Gitea rotates refresh tokens, so refreshes are serialized.
func (s *Service) GiteaAccessToken(ctx context.Context, c *Connection) (string, error) {
	if c.AccessToken == "" {
		return "", errors.New("gitea connection is not authorized yet")
	}
	if c.TokenExpires.IsZero() || time.Until(c.TokenExpires) > 2*time.Minute {
		return c.AccessToken, nil
	}
	s.refreshMu.Lock()
	defer s.refreshMu.Unlock()
	fresh, err := s.Connection(c.ID) // another goroutine may have refreshed already
	if err != nil {
		return "", err
	}
	if !fresh.TokenExpires.IsZero() && time.Until(fresh.TokenExpires) > 2*time.Minute {
		*c = *fresh
		return c.AccessToken, nil
	}
	if fresh.RefreshToken == "" {
		return "", errors.New("gitea token expired and no refresh token is stored; reconnect Gitea")
	}
	var t oauthToken
	body := map[string]string{"client_id": fresh.ClientID, "client_secret": fresh.ClientSecret, "refresh_token": fresh.RefreshToken, "grant_type": "refresh_token"}
	if err := s.doJSON(ctx, "POST", strings.TrimRight(fresh.BaseURL, "/")+"/login/oauth/access_token", nil, body, &t); err != nil {
		return "", fmt.Errorf("refresh failed (reconnect Gitea): %w", err)
	}
	if err := s.saveGiteaToken(fresh, t); err != nil {
		return "", err
	}
	*c = *fresh
	return c.AccessToken, nil
}

func (s *Service) giteaHeaders(ctx context.Context, c *Connection) (map[string]string, error) {
	tok, err := s.GiteaAccessToken(ctx, c)
	if err != nil {
		return nil, err
	}
	return map[string]string{"Authorization": "Bearer " + tok}, nil
}

func (s *Service) GiteaRepos(ctx context.Context, c *Connection) ([]RepoInfo, error) {
	h, err := s.giteaHeaders(ctx, c)
	if err != nil {
		return nil, err
	}
	var out []RepoInfo
	for page := 1; page <= 40; page++ {
		var raw []RepoInfo
		if err := s.doJSON(ctx, "GET", fmt.Sprintf("%s/api/v1/user/repos?limit=50&page=%d", strings.TrimRight(c.BaseURL, "/"), page), h, nil, &raw); err != nil {
			return nil, err
		}
		out = append(out, raw...)
		if len(raw) < 50 {
			break
		}
	}
	return out, nil
}

// GiteaCreateHook registers a push webhook on the repository.
func (s *Service) GiteaCreateHook(ctx context.Context, c *Connection, fullName, hookURL, secret string) error {
	owner, repo, ok := strings.Cut(fullName, "/")
	if !ok {
		return errors.New("invalid repository name")
	}
	h, err := s.giteaHeaders(ctx, c)
	if err != nil {
		return err
	}
	body := map[string]any{"type": "gitea", "active": true, "events": []string{"push"}, "config": map[string]string{"url": hookURL, "content_type": "json", "secret": secret}}
	return s.doJSON(ctx, "POST", fmt.Sprintf("%s/api/v1/repos/%s/%s/hooks", strings.TrimRight(c.BaseURL, "/"), url.PathEscape(owner), url.PathEscape(repo)), h, body, nil)
}
