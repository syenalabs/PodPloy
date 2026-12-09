package httpui

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/syenalabs/podploy/internal/deploy"
	"github.com/syenalabs/podploy/internal/edge"
	"github.com/syenalabs/podploy/internal/notify"
	"github.com/syenalabs/podploy/internal/security"
)

// cicdRoutes registers the deployment pipeline API: deployment detail,
// redeploy, cancel, deploy hooks, runtime logs and stats.
func (s *Server) cicdRoutes() {
	m := s.Mux
	m.Handle("GET /api/deployments/{id}", s.auth(http.HandlerFunc(s.deploymentGet)))
	m.Handle("POST /api/deployments/{id}/redeploy", s.auth(http.HandlerFunc(s.deploymentRedeploy)))
	m.Handle("POST /api/apps/{id}/deploy-hook", s.auth(http.HandlerFunc(s.appDeployHookRotate)))
	m.Handle("GET /api/apps/{id}/logs", s.auth(http.HandlerFunc(s.appLogs)))
	m.Handle("GET /api/apps/{id}/logs/stream", s.auth(http.HandlerFunc(s.appLogStream)))
	m.Handle("GET /api/apps/{id}/stats", s.auth(http.HandlerFunc(s.appStats)))
	m.Handle("GET /api/repositories/{id}/branches", s.auth(http.HandlerFunc(s.repositoryBranches)))
	m.HandleFunc("POST /api/hooks/deploy/{token}", s.deployHook)
}

// deployMeta describes what triggered a deployment.
type deployMeta struct {
	Source  string // manual, github-webhook, deploy-hook, redeploy, ...
	Actor   string
	Branch  string
	Commit  string // full SHA reported by the trigger, informational
	Message string
	Author  string
	// Pin builds exactly this commit instead of the branch tip.
	Pin string
}

const deploymentListColumns = `d.id,d.app_id,a.name AS app,d.status,d.stage,d.branch,d.commit_sha,d.commit_message,d.commit_author,d.image_tag,d.previous_image,d.trigger_source,d.requested_by,d.scheduled_at,d.created_at,d.started_at,d.finished_at`

func (s *Server) deployments(w http.ResponseWriter, r *http.Request) {
	q := `SELECT ` + deploymentListColumns + ` FROM deployments d JOIN apps a ON a.id=d.app_id`
	args := []any{}
	if appID := pathID(r.URL.Query().Get("app_id")); appID > 0 {
		q += ` WHERE d.app_id=?`
		args = append(args, appID)
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 500 {
		limit = 200
	}
	q += ` ORDER BY d.id DESC LIMIT ` + strconv.Itoa(limit)
	rows, e := s.DB.Query(q, args...)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}

func (s *Server) deploymentGet(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	rows, e := s.DB.Query(`SELECT `+deploymentListColumns+`,d.log_text,d.requested_commit FROM deployments d JOIN apps a ON a.id=d.app_id WHERE d.id=?`, id)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "deployment not found")
		return
	}
	writeJSON(w, 200, rows[0])
}

// queueDeployment records a new deployment for an app. Older queued
// deployments of the same app are superseded: the newest one builds the
// latest state anyway.
func (s *Server) queueDeployment(appID int64, source, actor string) (int64, bool, error) {
	return s.queueDeploymentMeta(appID, deployMeta{Source: source, Actor: actor})
}

func (s *Server) queueDeploymentMeta(appID int64, m deployMeta) (int64, bool, error) {
	rows, e := s.DB.Query(`SELECT require_approval,branch FROM apps WHERE id=?`, appID)
	if e != nil || len(rows) == 0 {
		return 0, false, fmt.Errorf("app not found")
	}
	approval := iv(rows[0]["require_approval"]) == 1
	status := "queued"
	if approval {
		status = "waiting_approval"
	}
	if m.Branch == "" {
		m.Branch = str(rows[0]["branch"])
	}
	if m.Pin == "" {
		// A pinned redeploy rebuilds history; never supersede newer work with it.
		_, _ = s.DB.Exec(`UPDATE deployments SET status='superseded',finished_at=?,log_text=log_text || 'Superseded by a newer deployment before it started.' || char(10) WHERE app_id=? AND status='queued' AND requested_commit=''`, now(), appID)
	}
	if len(m.Message) > 300 {
		m.Message = m.Message[:300]
	}
	id, e := s.DB.Exec(`INSERT INTO deployments(app_id,status,stage,trigger_source,requested_by,branch,commit_sha,commit_message,commit_author,requested_commit,created_at) VALUES(?,?,?,?,?,?,?,?,?,?,?)`,
		appID, status, "queued", m.Source, m.Actor, m.Branch, m.Commit, m.Message, m.Author, m.Pin, now())
	if e == nil {
		s.publishEvent("deployment.status", map[string]any{"deployment_id": id, "status": status, "app_id": appID})
	}
	return id, approval, e
}

// startDeployment queues a deployment and hands it to the worker unless it
// waits for approval.
func (s *Server) startDeployment(appID int64, m deployMeta) (int64, string, error) {
	depID, approval, err := s.queueDeploymentMeta(appID, m)
	if err != nil {
		return 0, "", err
	}
	if approval {
		return depID, "waiting_approval", nil
	}
	if s.Worker != nil {
		// If the in-memory queue is full the job stays queued in SQLite and
		// the worker's poller picks it up.
		_ = s.Worker.Enqueue(depID)
	}
	return depID, "queued", nil
}

func (s *Server) cancelScheduledDeployment(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	if id == 0 {
		writeError(w, 400, "invalid deployment ID")
		return
	}
	if !s.Worker.Cancel(id) {
		writeError(w, 409, "deployment is not queued, scheduled, waiting or running")
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "deployment.cancel", fmt.Sprint(id), "deployment canceled")
	writeJSON(w, 200, map[string]any{"ok": true, "status": "canceled"})
}

// deploymentRedeploy rebuilds exactly the commit of an earlier deployment.
func (s *Server) deploymentRedeploy(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	rows, e := s.DB.Query(`SELECT d.app_id,d.commit_sha,d.branch,d.commit_message,d.commit_author,a.source_type FROM deployments d JOIN apps a ON a.id=d.app_id WHERE d.id=?`, id)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "deployment not found")
		return
	}
	x := rows[0]
	sess, _ := s.session(r)
	m := deployMeta{Source: "redeploy", Actor: sess.Username, Branch: str(x["branch"])}
	if str(x["source_type"]) != deploy.SourceImage {
		sha := str(x["commit_sha"])
		if sha == "" || strings.HasPrefix(sha, "build-") {
			writeError(w, 409, "this deployment has no recorded commit to rebuild")
			return
		}
		m.Pin, m.Commit, m.Message, m.Author = sha, sha, str(x["commit_message"]), str(x["commit_author"])
	}
	depID, status, err := s.startDeployment(iv(x["app_id"]), m)
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	s.auditEvent(sess.Username, "deployment.redeploy", fmt.Sprint(depID), "rebuild of deployment "+fmt.Sprint(id))
	writeJSON(w, 202, map[string]any{"id": depID, "status": status})
}

// appDeployHookRotate creates (or replaces) the app's secret deploy hook.
func (s *Server) appDeployHookRotate(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	if rows, e := s.DB.Query(`SELECT id FROM apps WHERE id=?`, id); e != nil || len(rows) == 0 {
		writeError(w, 404, "app not found")
		return
	}
	token, err := security.RandomToken(30)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	token = strings.NewReplacer("+", "", "/", "", "=", "", "-", "", "_", "").Replace(token)
	token = fmt.Sprintf("%d%s", id, "x"+token)
	enc, err := security.Encrypt(s.Key, token)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	if _, err := s.DB.Exec(`UPDATE apps SET deploy_hook_enc=? WHERE id=?`, enc, id); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "app.deploy_hook", fmt.Sprint(id), "deploy hook URL regenerated")
	writeJSON(w, 200, map[string]any{"ok": true, "path": "/api/hooks/deploy/" + token})
}

func (s *Server) appDeployHookPath(appID int64) string {
	rows, _ := s.DB.Query(`SELECT deploy_hook_enc FROM apps WHERE id=?`, appID)
	if len(rows) == 0 {
		return ""
	}
	t, err := security.Decrypt(s.Key, str(rows[0]["deploy_hook_enc"]))
	if err != nil || t == "" {
		return ""
	}
	return "/api/hooks/deploy/" + t
}

// deployHook is the unauthenticated deploy trigger for external CI. The
// token (which starts with the app ID) is the credential.
func (s *Server) deployHook(w http.ResponseWriter, r *http.Request) {
	token := r.PathValue("token")
	i := strings.IndexByte(token, 'x')
	if i < 1 || len(token) < 20 {
		writeError(w, 404, "unknown deploy hook")
		return
	}
	appID, _ := strconv.ParseInt(token[:i], 10, 64)
	rows, e := s.DB.Query(`SELECT deploy_hook_enc,name FROM apps WHERE id=?`, appID)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "unknown deploy hook")
		return
	}
	want, err := security.Decrypt(s.Key, str(rows[0]["deploy_hook_enc"]))
	if err != nil || want == "" || !constantEqual(want, token) {
		writeError(w, 404, "unknown deploy hook")
		return
	}
	depID, status, err := s.startDeployment(appID, deployMeta{Source: "deploy-hook", Actor: "deploy hook"})
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	s.recordDelivery(0, appID, "deploy-hook", "deploy", "", "", "queued", fmt.Sprintf("deployment #%d %s", depID, status))
	s.auditEvent("deploy-hook", "deployment.request", fmt.Sprint(depID), str(rows[0]["name"]))
	writeJSON(w, 202, map[string]any{"ok": true, "deployment_id": depID, "status": status})
}

// recordDelivery keeps a short history of webhook deliveries so the app page
// can explain why a push did or did not deploy.
func (s *Server) recordDelivery(repoID, appID int64, provider, event, branch, commit, outcome, detail string) {
	if len(detail) > 500 {
		detail = detail[:500]
	}
	_, _ = s.DB.Exec(`INSERT INTO webhook_deliveries(repo_id,app_id,provider,event,branch,commit_sha,outcome,detail,created_at) VALUES(?,?,?,?,?,?,?,?,?)`, repoID, appID, provider, event, branch, commit, outcome, detail, now())
	_, _ = s.DB.Exec(`DELETE FROM webhook_deliveries WHERE id NOT IN (SELECT id FROM webhook_deliveries ORDER BY id DESC LIMIT 1000)`)
}

func (s *Server) appContainer(id int64) (string, bool) {
	rows, e := s.DB.Query(`SELECT slug FROM apps WHERE id=?`, id)
	if e != nil || len(rows) == 0 {
		return "", false
	}
	return "podploy-app-" + str(rows[0]["slug"]), true
}

func (s *Server) appLogs(w http.ResponseWriter, r *http.Request) {
	name, ok := s.appContainer(pathID(r.PathValue("id")))
	if !ok {
		writeError(w, 404, "app not found")
		return
	}
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	out, e := s.Podman.Logs(r.Context(), name, tail)
	if e != nil {
		writeJSON(w, 200, map[string]any{"logs": "", "error": "The container is not running yet. Deploy the app first. (" + strings.TrimSpace(e.Error()) + ")"})
		return
	}
	writeJSON(w, 200, map[string]any{"logs": out})
}

// noWriteTimeout lifts the server's write deadline for a long-lived stream.
func noWriteTimeout(w http.ResponseWriter) {
	_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
}

// appLogStream follows the app container's output as Server-Sent Events.
func (s *Server) appLogStream(w http.ResponseWriter, r *http.Request) {
	name, ok := s.appContainer(pathID(r.PathValue("id")))
	if !ok {
		writeError(w, 404, "app not found")
		return
	}
	flusher, fok := w.(http.Flusher)
	if !fok {
		writeError(w, 500, "streaming is not supported")
		return
	}
	noWriteTimeout(w)
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	if tail < 1 || tail > 5000 {
		tail = 200
	}
	bin := s.Podman.Binary
	if bin == "" {
		bin = "podman"
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "logs", "--follow", "--tail", strconv.Itoa(tail), name)
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	send := func(event, line string) {
		b, _ := json.Marshal(line)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, b)
		flusher.Flush()
	}
	pipe, err := cmd.StdoutPipe()
	if err != nil {
		send("error", err.Error())
		return
	}
	cmd.Stderr = cmd.Stdout
	if err := cmd.Start(); err != nil {
		send("error", err.Error())
		return
	}
	lines := make(chan string, 256)
	go func() {
		sc := bufio.NewScanner(pipe)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	send("ready", "")
	ticker := time.NewTicker(20 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			_ = cmd.Wait()
			return
		case l, more := <-lines:
			if !more {
				_ = cmd.Wait()
				send("end", "The container stopped or is not running.")
				return
			}
			send("line", l)
		case <-ticker.C:
			fmt.Fprint(w, ": keepalive\n\n")
			flusher.Flush()
		}
	}
}

func (s *Server) appStats(w http.ResponseWriter, r *http.Request) {
	name, ok := s.appContainer(pathID(r.PathValue("id")))
	if !ok {
		writeError(w, 404, "app not found")
		return
	}
	out := map[string]any{"container": name, "running": false}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if rows, err := s.Podman.JSON(ctx, "stats", "--no-stream", "--format", "json", name); err == nil && len(rows) > 0 {
		out["stats"] = rows[0]
		out["running"] = true
	}
	if rows, err := s.Podman.JSON(ctx, "inspect", "--type", "container", name); err == nil && len(rows) > 0 {
		if st, ok := rows[0]["State"].(map[string]any); ok {
			out["state"] = st["Status"]
			out["started_at"] = st["StartedAt"]
			out["restarts"] = rows[0]["RestartCount"]
		}
	}
	writeJSON(w, 200, out)
}

// repositoryBranches lists the branches that exist in a repository.
func (s *Server) repositoryBranches(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	rows, e := s.DB.Query(`SELECT clone_url,default_branch FROM repositories WHERE id=?`, id)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "repository not found")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	u, token, e := s.Git.RepoCredentials(ctx, id)
	if e != nil {
		writeError(w, 502, e.Error())
		return
	}
	cmd := exec.CommandContext(ctx, s.gitBinary(), "ls-remote", "--heads", str(rows[0]["clone_url"]))
	cmd.Env = gitCommandEnv(u, token)
	out, err := cmd.Output()
	if err != nil {
		writeError(w, 502, "could not list branches: "+err.Error())
		return
	}
	branches := []string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if _, ref, ok := strings.Cut(line, "\trefs/heads/"); ok {
			branches = append(branches, ref)
		}
	}
	writeJSON(w, 200, map[string]any{"default_branch": str(rows[0]["default_branch"]), "branches": branches})
}

func (s *Server) gitBinary() string {
	if s.Cfg.GitBinary != "" {
		return s.Cfg.GitBinary
	}
	return "git"
}

// syncEdge regenerates Caddy routes after an app's hostname changes. It is a
// no-op until the edge has been set up on the Edge & routing page.
func (s *Server) syncEdge(ctx context.Context) {
	if !s.Edge.Configured() {
		return
	}
	admin, _ := s.getSetting("admin_domain")
	rows, e := s.DB.Query(`SELECT domain,host_port,name FROM apps WHERE domain!='' ORDER BY id`)
	if e != nil {
		return
	}
	routes := make([]edge.Route, 0, len(rows))
	for _, r := range rows {
		routes = append(routes, edge.Route{Domain: str(r["domain"]), Port: int(iv(r["host_port"])), Name: str(r["name"])})
	}
	if err := s.Edge.SyncRoutes(ctx, admin, routes); err != nil {
		s.auditEvent("system", "edge.sync", "caddy", "route update failed: "+err.Error())
	}
}

func (s *Server) notifyWebhookSave(w http.ResponseWriter, r *http.Request) {
	var in struct {
		URL string `json:"url"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	in.URL = strings.TrimSpace(in.URL)
	if in.URL != "" && !notify.ValidWebhookURL(in.URL) {
		writeError(w, 400, "the webhook URL must start with https://")
		return
	}
	if err := s.setSetting("notify_webhook_url", in.URL); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "settings.webhook", "notifications", map[bool]string{true: "chat webhook removed", false: "chat webhook saved"}[in.URL == ""])
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) notifyWebhookTest(w http.ResponseWriter, r *http.Request) {
	u, _ := s.getSetting("notify_webhook_url")
	if u == "" {
		writeError(w, 400, "save a webhook URL first")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 12*time.Second)
	defer cancel()
	if err := (notify.Webhook{URL: u}).Send(ctx, "PodPloy notification test: deployments will be reported here."); err != nil {
		writeError(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
