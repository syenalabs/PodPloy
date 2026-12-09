package deploy

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFiles(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, body := range files {
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestDetectBuild(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		kind  string
		want  []string
	}{
		{"node", map[string]string{"package.json": `{"scripts":{"build":"vite build","start":"node dist/server.js"}}`, "pnpm-lock.yaml": ""}, "node", []string{"pnpm install --frozen-lockfile", "RUN npm run build", `"npm run start"`, "ENV PORT=3000"}},
		{"python-procfile", map[string]string{"requirements.txt": "flask\ngunicorn\n", "Procfile": "web: gunicorn app:app --bind 0.0.0.0:$PORT\n"}, "python", []string{"pip install --no-cache-dir -r requirements.txt", "gunicorn app:app --bind 0.0.0.0:$PORT"}},
		{"fastapi", map[string]string{"requirements.txt": "fastapi\nuvicorn\n", "main.py": ""}, "python", []string{"uvicorn main:app --host 0.0.0.0 --port $PORT"}},
		{"django", map[string]string{"requirements.txt": "django\ngunicorn\n", "manage.py": "", "mysite/wsgi.py": ""}, "python", []string{"gunicorn mysite.wsgi --bind 0.0.0.0:$PORT"}},
		{"go", map[string]string{"go.mod": "module x\n", "main.go": "package main"}, "go", []string{"golang:1.24-alpine", "go build", "/app/server"}},
		{"static", map[string]string{"index.html": "<h1>hi</h1>"}, "static", []string{"COPY . /srv", ":3000 {"}},
	}
	for _, c := range cases {
		d, err := DetectBuild(writeFiles(t, c.files), "docker.io/library/caddy:2-alpine", 3000, "")
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if d.Kind != c.kind {
			t.Fatalf("%s: kind %s, want %s", c.name, d.Kind, c.kind)
		}
		for _, w := range c.want {
			if !strings.Contains(d.Dockerfile, w) {
				t.Fatalf("%s: Dockerfile lacks %q:\n%s", c.name, w, d.Dockerfile)
			}
		}
	}
	if _, err := DetectBuild(writeFiles(t, map[string]string{"package.json": `{}`}), "caddy", 3000, ""); err == nil {
		t.Fatal("node project without a start script should ask for a start command")
	}
	if d, err := DetectBuild(writeFiles(t, map[string]string{"package.json": `{}`}), "caddy", 3000, "node app.js"); err != nil || !strings.Contains(d.Dockerfile, "node app.js") {
		t.Fatalf("start command should be used: %v", err)
	}
	if _, err := DetectBuild(writeFiles(t, map[string]string{"README.md": "x"}), "caddy", 3000, ""); err == nil {
		t.Fatal("unknown project should fail with guidance")
	}
}
