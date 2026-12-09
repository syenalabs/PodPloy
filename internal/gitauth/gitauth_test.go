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
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/syenalabs/podploy/internal/security"
	"github.com/syenalabs/podploy/internal/store"
)

func testService(t *testing.T) *Service {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	key := make([]byte, 32)
	return New(db, key)
}

func testPEM(t *testing.T) (*rsa.PrivateKey, string) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return k, string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(k)}))
}

func TestAppJWTVerifies(t *testing.T) {
	k, p := testPEM(t)
	now := time.Unix(1_800_000_000, 0)
	tok, err := AppJWT(42, p, now)
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("bad jwt %q", tok)
	}
	sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(&k.PublicKey, crypto.SHA256, sum[:], sig); err != nil {
		t.Fatalf("signature: %v", err)
	}
	raw, _ := base64.RawURLEncoding.DecodeString(parts[1])
	var c map[string]any
	_ = json.Unmarshal(raw, &c)
	if c["iss"] != "42" || int64(c["exp"].(float64)) != now.Add(9*time.Minute).Unix() {
		t.Fatalf("claims %v", c)
	}
}

func TestManifestOmitsWebhookWhenPrivate(t *testing.T) {
	m := GitHubManifest("podploy-x", "http://localhost:8100", "")
	if _, ok := m["hook_attributes"]; ok {
		t.Fatal("hook attributes must be omitted without a public URL")
	}
	m = GitHubManifest("podploy-x", "https://deploy.example.com", "https://deploy.example.com/webhooks/github-app/1")
	if m["redirect_url"] != "https://deploy.example.com/git/github/callback" || m["hook_attributes"] == nil {
		t.Fatalf("manifest %v", m)
	}
	if a := GitHubManifestAction("acme", "st"); a != GitHubWeb+"/organizations/acme/settings/apps/new?state=st" {
		t.Fatal(a)
	}
}

func TestGitHubFlowAndCredentials(t *testing.T) {
	_, p := testPEM(t)
	var tokenCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == "POST" && r.URL.Path == "/app-manifests/abc/conversions":
			json.NewEncoder(w).Encode(map[string]any{"id": 7, "slug": "podploy-x", "name": "podploy-x", "html_url": "https://github.com/apps/podploy-x", "client_id": "cid", "client_secret": "csec", "webhook_secret": "whs", "pem": p, "owner": map[string]string{"login": "heisen"}})
		case r.URL.Path == "/app/installations":
			if !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ey") {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode([]map[string]any{{"id": 99, "account": map[string]string{"login": "heisen"}}})
		case r.URL.Path == "/app/installations/99/access_tokens":
			tokenCalls++
			json.NewEncoder(w).Encode(map[string]any{"token": "ghs_inst", "expires_at": time.Now().Add(time.Hour)})
		case r.URL.Path == "/installation/repositories":
			if r.Header.Get("Authorization") != "Bearer ghs_inst" {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode(map[string]any{"repositories": []map[string]any{{"full_name": "heisen/app", "clone_url": "https://github.com/heisen/app.git", "default_branch": "main", "private": true}}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := GitHubAPI
	GitHubAPI = srv.URL
	defer func() { GitHubAPI = old }()

	s := testService(t)
	id, err := s.DB.Exec(`INSERT INTO git_connections(provider,status,oauth_state,state_expires_at,created_at) VALUES('github','pending','state-0123456789abcdef',?,?)`, time.Now().Add(time.Hour).UTC().Format(time.RFC3339), "now")
	if err != nil {
		t.Fatal(err)
	}
	c, err := s.ConnectionByState("github", "state-0123456789abcdef")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.ConnectionByState("github", "state-0123456789abcdef"); err == nil {
		t.Fatal("state must be single-use")
	}
	ctx := context.Background()
	if err := s.CompleteGitHubManifest(ctx, c, "abc"); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Connection(id)
	if c.Status != "active" || c.AppID != 7 || c.WebhookSecret != "whs" || c.PrivateKey != p {
		t.Fatalf("connection not activated: %+v", c)
	}
	repos, err := s.GitHubRepos(ctx, c)
	if err != nil || len(repos) != 1 || repos[0].InstallationID != 99 {
		t.Fatalf("repos %v %v", repos, err)
	}
	rid, _ := s.DB.Exec(`INSERT INTO repositories(name,provider,clone_url,default_branch,created_at,auth_type,connection_id,installation_id,full_name) VALUES('a','github','https://github.com/heisen/app.git','main','now','github_app',?,99,'heisen/app')`, id)
	u, tok, err := s.RepoCredentials(ctx, rid)
	if err != nil || u != "x-access-token" || tok != "ghs_inst" {
		t.Fatalf("creds %q %q %v", u, tok, err)
	}
	if tokenCalls != 1 {
		t.Fatalf("installation token should be cached, got %d calls", tokenCalls)
	}
}

func TestTokenCredentialsDefaultUsername(t *testing.T) {
	s := testService(t)
	enc, _ := security.Encrypt(s.Key, "pat")
	rid, _ := s.DB.Exec(`INSERT INTO repositories(name,provider,clone_url,default_branch,token_enc,created_at) VALUES('a','gitea','https://g/x.git','main',?,'now')`, enc)
	u, tok, err := s.RepoCredentials(context.Background(), rid)
	if err != nil || u != "git" || tok != "pat" {
		t.Fatalf("%q %q %v", u, tok, err)
	}
}

func TestGiteaOAuthAndRefresh(t *testing.T) {
	refreshes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/login/oauth/access_token":
			var in map[string]string
			json.NewDecoder(r.Body).Decode(&in)
			if in["client_secret"] != "sec" {
				w.WriteHeader(401)
				return
			}
			if in["grant_type"] == "refresh_token" {
				refreshes++
				if in["refresh_token"] != "r1" {
					w.WriteHeader(400)
					return
				}
				json.NewEncoder(w).Encode(map[string]any{"access_token": "a2", "refresh_token": "r2", "expires_in": 3600})
				return
			}
			// first token is already about to expire, forcing a refresh
			json.NewEncoder(w).Encode(map[string]any{"access_token": "a1", "refresh_token": "r1", "expires_in": 30})
		case "/api/v1/user":
			json.NewEncoder(w).Encode(map[string]string{"login": "heisen"})
		case "/api/v1/user/repos":
			if r.Header.Get("Authorization") != "Bearer a2" {
				w.WriteHeader(401)
				return
			}
			json.NewEncoder(w).Encode([]map[string]any{{"full_name": "heisen/app", "clone_url": srvURL(r) + "/heisen/app.git", "default_branch": "dev"}})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	s := testService(t)
	sec, _ := security.Encrypt(s.Key, "sec")
	id, _ := s.DB.Exec(`INSERT INTO git_connections(provider,status,base_url,client_id,client_secret_enc,oauth_state,state_expires_at,created_at) VALUES('gitea','pending',?,'cid',?,'gstate-0123456789abcd',?,'now')`, srv.URL, sec, time.Now().Add(time.Hour).UTC().Format(time.RFC3339))
	c, err := s.ConnectionByState("gitea", "gstate-0123456789abcd")
	if err != nil {
		t.Fatal(err)
	}
	if u := GiteaAuthorizeURL(c, "https://d/git/gitea/callback", "st"); !strings.HasPrefix(u, srv.URL+"/login/oauth/authorize?") || !strings.Contains(u, "client_id=cid") {
		t.Fatal(u)
	}
	ctx := context.Background()
	if err := s.CompleteGiteaOAuth(ctx, c, "code", "https://d/git/gitea/callback"); err != nil {
		t.Fatal(err)
	}
	c, _ = s.Connection(id)
	if c.Status != "active" || c.AccountLogin != "heisen" {
		t.Fatalf("%+v", c)
	}
	repos, err := s.GiteaRepos(ctx, c)
	if err != nil || len(repos) != 1 || refreshes != 1 {
		t.Fatalf("repos=%v err=%v refreshes=%d", repos, err, refreshes)
	}
	c, _ = s.Connection(id)
	if c.RefreshToken != "r2" || c.AccessToken != "a2" {
		t.Fatalf("rotated tokens not stored: %+v", c)
	}
}

func srvURL(r *http.Request) string { return "http://" + r.Host }
