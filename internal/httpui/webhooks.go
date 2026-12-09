package httpui

import (
	"crypto/hmac"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"

	"github.com/syenalabs/podploy/internal/security"
)

func (s *Server) githubWebhook(w http.ResponseWriter, r *http.Request) {
	s.handleWebhook(w, r, "github")
}
func (s *Server) giteaWebhook(w http.ResponseWriter, r *http.Request) { s.handleWebhook(w, r, "gitea") }
func (s *Server) handleWebhook(w http.ResponseWriter, r *http.Request, provider string) {
	id := pathID(r.PathValue("id"))
	if id == 0 {
		writeError(w, 404, "repository not found")
		return
	}
	rows, e := s.DB.Query(`SELECT provider,webhook_secret_enc FROM repositories WHERE id=?`, id)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "repository not found")
		return
	}
	if str(rows[0]["provider"]) != provider {
		writeError(w, 404, "provider does not match repository")
		return
	}
	secret, e := security.Decrypt(s.Key, str(rows[0]["webhook_secret_enc"]))
	if e != nil || secret == "" {
		writeError(w, 401, "webhook secret is not configured")
		return
	}
	body, e := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if e != nil {
		writeError(w, 413, "webhook payload too large")
		return
	}
	signature := r.Header.Get("X-Hub-Signature-256")
	if provider == "gitea" {
		signature = r.Header.Get("X-Gitea-Signature")
		if signature == "" {
			signature = r.Header.Get("X-Hub-Signature-256")
		}
	}
	if strings.HasPrefix(signature, "sha256=") {
		signature = strings.TrimPrefix(signature, "sha256=")
	}
	expected, _ := hex.DecodeString(security.HMACSHA256(secret, body))
	provided, _ := hex.DecodeString(signature)
	if len(provided) == 0 || !hmac.Equal(expected, provided) {
		writeError(w, 401, "invalid webhook signature")
		return
	}
	event := r.Header.Get("X-GitHub-Event")
	if provider == "gitea" {
		event = r.Header.Get("X-Gitea-Event")
		if event == "" {
			event = r.Header.Get("X-GitHub-Event")
		}
	}
	if event != "push" {
		writeJSON(w, 202, map[string]any{"ok": true, "ignored": true, "reason": "event is not push"})
		return
	}
	var payload pushPayload
	if e = json.Unmarshal(body, &payload); e != nil {
		writeError(w, 400, "invalid webhook JSON")
		return
	}
	queued, waiting, ignored := s.triggerPush(id, provider, payload)
	if ignored != "" {
		writeJSON(w, 202, map[string]any{"ok": true, "ignored": true, "reason": ignored})
		return
	}
	writeJSON(w, 202, map[string]any{"ok": true, "queued": queued, "waiting_approval": waiting, "commit": payload.After})
}

type pushPayload struct {
	Ref        string `json:"ref"`
	After      string `json:"after"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// triggerPush queues deployments for every auto-deploy app on the pushed
// branch of a repository. A non-empty reason means the push was ignored.
func (s *Server) triggerPush(id int64, provider string, payload pushPayload) (queued, waiting int, ignored string) {
	if !strings.HasPrefix(payload.Ref, "refs/heads/") {
		return 0, 0, "not a branch push"
	}
	branch := strings.TrimPrefix(payload.Ref, "refs/heads/")
	apps, e := s.DB.Query(`SELECT id,branch,auto_deploy FROM apps WHERE repo_id=?`, id)
	if e != nil {
		return 0, 0, "database error: " + e.Error()
	}
	for _, a := range apps {
		if str(a["branch"]) != branch || iv(a["auto_deploy"]) != 1 {
			continue
		}
		depID, approval, err := s.queueDeployment(iv(a["id"]), provider+"-webhook", "webhook")
		if err != nil {
			continue
		}
		if approval {
			waiting++
		} else if s.Worker.Enqueue(depID) == nil {
			queued++
		}
	}
	s.auditEvent("webhook", provider+".push", strconv.FormatInt(id, 10), fmt.Sprintf("%s branch %s; queued=%d approval=%d", payload.Repository.FullName, branch, queued, waiting))
	return queued, waiting, ""
}
