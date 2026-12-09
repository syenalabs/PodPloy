package httpui

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestInternetReachable(t *testing.T) {
	cases := map[string]bool{
		"http://localhost:8100":         false,
		"http://127.0.0.1:8100":         false,
		"http://192.168.1.20:8100":      false,
		"http://myserver:8100":          false,
		"https://deploy.example.com":    true,
		"http://203.0.113.10:8100":      true,
		"https://box.internal":          false,
		"https://deploy.example.com:84": true,
	}
	for u, want := range cases {
		if got := internetReachable(u); got != want {
			t.Errorf("%s: got %v want %v", u, got, want)
		}
	}
}

func TestPublicBaseURL(t *testing.T) {
	s := &Server{}
	s.Cfg.PublicURL = "https://deploy.example.com/"
	r := httptest.NewRequest("GET", "http://127.0.0.1:8100/api/git/connections", nil)
	if got := s.publicBaseURL(r); got != "https://deploy.example.com" {
		t.Fatal(got)
	}
}

func TestGitHubLoginOK(t *testing.T) {
	if !githubLoginOK("syena-labs") || githubLoginOK("bad/org") || githubLoginOK(strings.Repeat("a", 40)) {
		t.Fatal("github login validation")
	}
}

func TestPagesUseVersionedAssets(t *testing.T) {
	w := httptest.NewRecorder()
	servePage(w, "web/index.html")
	body := w.Body.String()
	if !strings.Contains(body, "/static/app.js?v="+assetVersion("app.js")) || assetVersion("app.js") == "" {
		t.Fatal("index.html must reference a versioned app.js")
	}
	if w.Header().Get("Cache-Control") != "no-store" {
		t.Fatal("pages must not be cached")
	}
}
