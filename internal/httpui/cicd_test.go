package httpui

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestPushWatchPathsSupersedeAndDeliveries(t *testing.T) {
	s := testServer(t)
	code, out := call(t, s.appCreate, "POST", "", map[string]any{
		"name": "api", "source_type": "git", "repo_id": 1, "branch": "main", "container_port": 3000, "host_port": 20100,
		"auto_deploy": true, "watch_paths": []string{"/services/api/"},
	})
	if code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	push := func(files ...string) (int, int, string) {
		p := pushPayload{Ref: "refs/heads/main", After: strings.Repeat("a", 40)}
		p.Commits = []pushCommit{{Modified: files, Message: "change\n\nbody"}}
		p.Commits[0].Author.Name = "Dev"
		return s.triggerPush(1, "github", p)
	}
	if q, _, _ := push("docs/readme.md"); q != 0 {
		t.Fatalf("push outside watch paths should not deploy, queued %d", q)
	}
	if q, _, _ := push("services/api/main.go"); q != 1 {
		t.Fatalf("push inside watch path should deploy, queued %d", q)
	}
	if q, _, _ := push("services/api/other.go"); q != 1 {
		t.Fatalf("second push should deploy, queued %d", q)
	}
	rows, _ := s.DB.Query(`SELECT status,commit_message,commit_author,branch FROM deployments ORDER BY id`)
	if len(rows) != 2 || rows[0]["status"] != "superseded" || rows[1]["status"] != "queued" || rows[1]["commit_message"] != "change" || rows[1]["commit_author"] != "Dev" || rows[1]["branch"] != "main" {
		t.Fatalf("unexpected deployments: %v", rows)
	}
	if _, _, reason := s.triggerPush(1, "github", pushPayload{Ref: "refs/heads/main", After: strings.Repeat("0", 40), Deleted: true}); reason != "branch deleted" {
		t.Fatalf("deleted branch should be ignored, got %q", reason)
	}
	d, _ := s.DB.Query(`SELECT outcome,detail FROM webhook_deliveries ORDER BY id`)
	if len(d) != 4 || d[0]["outcome"] != "ignored" || !strings.Contains(str(d[0]["detail"]), "watched paths") || d[1]["outcome"] != "queued" {
		t.Fatalf("unexpected deliveries: %v", d)
	}
}

func TestDeployHook(t *testing.T) {
	s := testServer(t)
	if code, out := call(t, s.appCreate, "POST", "", map[string]any{"name": "web", "source_type": "image", "image": "docker.io/library/nginx:1.27", "container_port": 80, "host_port": 20110}); code != 201 {
		t.Fatalf("create: %d %v", code, out)
	}
	code, out := call(t, s.appDeployHookRotate, "POST", "1", nil)
	if code != 200 {
		t.Fatalf("rotate: %d %v", code, out)
	}
	path := out["path"].(string)
	token := strings.TrimPrefix(path, "/api/hooks/deploy/")
	hit := func(tok string) int {
		r := httptest.NewRequest("POST", "/api/hooks/deploy/"+tok, nil)
		r.SetPathValue("token", tok)
		w := httptest.NewRecorder()
		s.deployHook(w, r)
		return w.Code
	}
	if c := hit(token); c != 202 {
		t.Fatalf("valid hook: %d", c)
	}
	if c := hit(token[:len(token)-1] + "Z"); c != 404 {
		t.Fatalf("wrong token: %d", c)
	}
	if c := hit("2x" + token[2:]); c != 404 {
		t.Fatalf("token for another app: %d", c)
	}
	rows, _ := s.DB.Query(`SELECT trigger_source,status FROM deployments`)
	if len(rows) != 1 || rows[0]["trigger_source"] != "deploy-hook" {
		t.Fatalf("unexpected deployments: %v", rows)
	}
}
