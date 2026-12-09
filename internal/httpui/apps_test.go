package httpui

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/syenalabs/podploy/internal/store"
)

func testServer(t *testing.T) *Server {
	t.Helper()
	db, err := store.Open(filepath.Join(t.TempDir(), "podploy.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if err := store.Migrate(db); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO repositories(name,provider,clone_url,default_branch,created_at) VALUES('repo','github','https://github.com/o/r.git','main','t')`); err != nil {
		t.Fatal(err)
	}
	return &Server{DB: db, Key: bytes.Repeat([]byte{7}, 32)}
}

func call(t *testing.T, h http.HandlerFunc, method, id string, body any) (int, map[string]any) {
	t.Helper()
	b, _ := json.Marshal(body)
	r := httptest.NewRequest(method, "/api/apps", bytes.NewReader(b))
	if id != "" {
		r.SetPathValue("id", id)
	}
	w := httptest.NewRecorder()
	h(w, r)
	out := map[string]any{}
	_ = json.Unmarshal(w.Body.Bytes(), &out)
	return w.Code, out
}

func TestCreateEditAndReadAppSettings(t *testing.T) {
	s := testServer(t)
	code, out := call(t, s.appCreate, "POST", "", map[string]any{
		"name": "API", "source_type": "git", "repo_id": 1, "branch": "main", "dockerfile": "docker/Dockerfile", "build_context": "services/api",
		"build_args": map[string]string{"NODE_ENV": "production"}, "container_port": 3000, "host_port": 20080,
		"network_mode": "custom", "network_name": "backend", "volumes": []string{"api-data:/data"}, "ports": []string{"9229:9229"},
		"restart_policy": "on-failure", "memory_limit": "1g", "cpu_limit": "2", "env": map[string]string{"DATABASE_URL": "postgres://db/app"},
		"auto_deploy": true,
	})
	if code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	code, out = call(t, s.appGet, "GET", "1", nil)
	app := out["app"].(map[string]any)
	if code != 200 || app["network_name"] != "backend" || app["build_context"] != "services/api" || app["volumes"] != "api-data:/data" || app["extra_ports"] != "9229:9229/tcp" {
		t.Fatalf("get: %d %v", code, app)
	}
	if app["env"].(map[string]any)["DATABASE_URL"] != "postgres://db/app" || app["build_args"].(map[string]any)["NODE_ENV"] != "production" {
		t.Fatalf("env/build args not returned: %v", app)
	}
	if _, leaked := app["env_enc"]; leaked {
		t.Fatal("encrypted columns should not be listed")
	}

	// Switch the same app to a prebuilt image with new variables.
	code, out = call(t, s.appUpdate, "PUT", "1", map[string]any{
		"name": "API", "source_type": "image", "image": "ghcr.io/org/api:2", "container_port": 3000, "host_port": 20080,
		"network_mode": "bridge", "publish_address": "0.0.0.0", "env": map[string]string{"LOG_LEVEL": "debug"},
	})
	if code != 200 {
		t.Fatalf("update: %d %v", code, out)
	}
	_, out = call(t, s.appGet, "GET", "1", nil)
	app = out["app"].(map[string]any)
	env := app["env"].(map[string]any)
	if app["source_type"] != "image" || app["image"] != "ghcr.io/org/api:2" || app["repo_id"] != nil || app["publish_address"] != "0.0.0.0" || env["LOG_LEVEL"] != "debug" || env["DATABASE_URL"] != nil {
		t.Fatalf("after update: %v", app)
	}
}

func TestCreateImageAppAndPortConflicts(t *testing.T) {
	s := testServer(t)
	code, out := call(t, s.appCreate, "POST", "", map[string]any{"name": "nginx", "source_type": "image", "image": "docker.io/library/nginx:1.27", "container_port": 80, "host_port": 20090})
	if code != 201 {
		t.Fatalf("create image app: %d %v", code, out)
	}
	code, _ = call(t, s.appCreate, "POST", "", map[string]any{"name": "other", "source_type": "image", "image": "nginx", "container_port": 80, "host_port": 20090})
	if code != 409 {
		t.Fatalf("expected host port conflict, got %d", code)
	}
	code, _ = call(t, s.appCreate, "POST", "", map[string]any{"name": "bad", "source_type": "git", "repo_id": 99, "branch": "main", "container_port": 80, "host_port": 20091})
	if code != 400 {
		t.Fatalf("expected missing repository error, got %d", code)
	}
	code, _ = call(t, s.appCreate, "POST", "", map[string]any{"name": "vol", "source_type": "image", "image": "nginx", "container_port": 80, "host_port": 20092, "volumes": []string{"/etc/../root:/x"}})
	if code != 400 {
		t.Fatalf("expected volume validation error, got %d", code)
	}
	code, _ = call(t, s.appUpdate, "PUT", "42", map[string]any{"name": "x", "source_type": "image", "image": "nginx", "container_port": 80, "host_port": 20093})
	if code != 404 {
		t.Fatalf("expected 404 for unknown app, got %d", code)
	}
	code, out = call(t, s.apps, "GET", "", nil)
	if code != 200 {
		t.Fatalf("list: %d %v", code, out)
	}
}
