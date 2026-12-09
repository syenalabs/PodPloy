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

	"github.com/syenalabs/podploy/internal/deploy"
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
	event := r.Header.Get("X-GitHub-Event")
	if provider == "gitea" {
		event = r.Header.Get("X-Gitea-Event")
		if event == "" {
			event = r.Header.Get("X-GitHub-Event")
		}
	}
	if len(provided) == 0 || !hmac.Equal(expected, provided) {
		s.recordDelivery(id, 0, provider, event, "", "", "rejected", "invalid signature: the webhook secret in "+provider+" does not match the one saved in PodPloy")
		writeError(w, 401, "invalid webhook signature")
		return
	}
	if event != "push" {
		if event != "ping" {
			s.recordDelivery(id, 0, provider, event, "", "", "ignored", "event is not push")
		} else {
			s.recordDelivery(id, 0, provider, event, "", "", "ok", "webhook connected")
		}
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

type pushCommit struct {
	ID       string   `json:"id"`
	Message  string   `json:"message"`
	Added    []string `json:"added"`
	Removed  []string `json:"removed"`
	Modified []string `json:"modified"`
	Author   struct {
		Name string `json:"name"`
	} `json:"author"`
}

type pushPayload struct {
	Ref        string       `json:"ref"`
	After      string       `json:"after"`
	Deleted    bool         `json:"deleted"`
	Commits    []pushCommit `json:"commits"`
	HeadCommit *pushCommit  `json:"head_commit"`
	Repository struct {
		FullName string `json:"full_name"`
	} `json:"repository"`
}

// changedFiles lists every path a push touched (empty when the provider did
// not include file lists).
func (p pushPayload) changedFiles() []string {
	var out []string
	for _, c := range p.Commits {
		out = append(out, c.Added...)
		out = append(out, c.Removed...)
		out = append(out, c.Modified...)
	}
	return out
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return strings.TrimSpace(s)
}

// triggerPush queues deployments for every auto-deploy app on the pushed
// branch of a repository. A non-empty reason means the push was ignored.
func (s *Server) triggerPush(id int64, provider string, payload pushPayload) (queued, waiting int, ignored string) {
	branch := strings.TrimPrefix(payload.Ref, "refs/heads/")
	record := func(appID int64, outcome, detail string) {
		s.recordDelivery(id, appID, provider, "push", branch, payload.After, outcome, detail)
	}
	if !strings.HasPrefix(payload.Ref, "refs/heads/") {
		record(0, "ignored", "not a branch push ("+payload.Ref+")")
		return 0, 0, "not a branch push"
	}
	if payload.Deleted || strings.Trim(payload.After, "0") == "" {
		record(0, "ignored", "branch deleted")
		return 0, 0, "branch deleted"
	}
	apps, e := s.DB.Query(`SELECT id,name,branch,auto_deploy,watch_paths FROM apps WHERE repo_id=?`, id)
	if e != nil {
		return 0, 0, "database error: " + e.Error()
	}
	meta := deployMeta{Source: provider + "-webhook", Actor: "webhook", Branch: branch, Commit: payload.After}
	if hc := payload.HeadCommit; hc != nil {
		meta.Message, meta.Author = firstLine(hc.Message), hc.Author.Name
	} else if n := len(payload.Commits); n > 0 {
		meta.Message, meta.Author = firstLine(payload.Commits[n-1].Message), payload.Commits[n-1].Author.Name
	}
	changed := payload.changedFiles()
	matched := 0
	for _, a := range apps {
		appID := iv(a["id"])
		if str(a["branch"]) != branch {
			continue
		}
		matched++
		if iv(a["auto_deploy"]) != 1 {
			record(appID, "ignored", str(a["name"])+": automatic deploys are off")
			continue
		}
		spec := deploy.AppSpec{WatchPaths: deploy.SplitLines(str(a["watch_paths"]))}
		if !spec.MatchesPaths(changed) {
			record(appID, "ignored", str(a["name"])+": no changes under watched paths "+strings.Join(spec.WatchPaths, ", "))
			continue
		}
		depID, status, err := s.startDeployment(appID, meta)
		if err != nil {
			record(appID, "error", err.Error())
			continue
		}
		if status == "waiting_approval" {
			waiting++
		} else {
			queued++
		}
		record(appID, status, fmt.Sprintf("%s: deployment #%d", str(a["name"]), depID))
	}
	if matched == 0 {
		record(0, "ignored", "no application deploys branch "+branch)
	}
	s.auditEvent("webhook", provider+".push", strconv.FormatInt(id, 10), fmt.Sprintf("%s branch %s; queued=%d approval=%d", payload.Repository.FullName, branch, queued, waiting))
	return queued, waiting, ""
}
