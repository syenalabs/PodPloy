package deploy

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/syenalabs/podploy/internal/config"
	"github.com/syenalabs/podploy/internal/podman"
	"github.com/syenalabs/podploy/internal/security"
	"github.com/syenalabs/podploy/internal/store"
)

type Worker struct {
	DB       *store.DB
	Cfg      config.Config
	Podman   podman.Client
	Key      []byte
	Queue    chan int64
	Notify   func(string)
	OnEvent  func(string, any)
	queueMu  sync.Mutex
	enqueued map[int64]bool
}

func NewWorker(db *store.DB, cfg config.Config, pc podman.Client, key []byte) *Worker {
	return &Worker{DB: db, Cfg: cfg, Podman: pc, Key: key, Queue: make(chan int64, cfg.WorkerQueueSize), enqueued: make(map[int64]bool)}
}
func (w *Worker) Start(ctx context.Context) {
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case id := <-w.Queue:
				w.queueMu.Lock()
				delete(w.enqueued, id)
				w.queueMu.Unlock()
				w.run(ctx, id)
			}
		}
	}()
	go func() {
		// Schedules live in SQLite, so they survive Podploy restarts.
		// Poll queued jobs too: a full in-memory queue must not lose a job.
		if err := w.scheduleDue(); err != nil { /* surfaced through worker logs / next poll */
		}
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				_ = w.scheduleDue()
				w.enqueueQueued()
			}
		}
	}()
}
func (w *Worker) ResumeQueued() {
	// A process that exited while a build was marked running did not finish it.
	_, _ = w.DB.Exec(`UPDATE deployments SET status='queued',started_at='',log_text=substr(log_text || char(10) || 'Recovered after Podploy restart; retrying deployment.', -200000) WHERE status='running'`)
	w.enqueueQueued()
}
func (w *Worker) enqueueQueued() {
	rows, err := w.DB.Query(`SELECT id FROM deployments WHERE status='queued' ORDER BY id LIMIT ?`, w.Cfg.WorkerQueueSize)
	if err != nil {
		return
	}
	for _, row := range rows {
		_ = w.Enqueue(intVal(row["id"]))
	}
}
func (w *Worker) scheduleDue() error {
	rows, err := w.DB.Query(`SELECT d.id,a.require_approval FROM deployments d JOIN apps a ON a.id=d.app_id WHERE d.status='scheduled' AND d.scheduled_at!='' AND d.scheduled_at<=? ORDER BY d.scheduled_at`, now())
	if err != nil {
		return err
	}
	for _, row := range rows {
		id := intVal(row["id"])
		if intVal(row["require_approval"]) == 1 {
			_, _ = w.DB.Exec(`UPDATE deployments SET status='waiting_approval' WHERE id=? AND status='scheduled'`, id)
			if w.OnEvent != nil {
				w.OnEvent("deployment.status", map[string]any{"deployment_id": id, "status": "waiting_approval"})
			}
		} else {
			_, _ = w.DB.Exec(`UPDATE deployments SET status='queued' WHERE id=? AND status='scheduled'`, id)
			_ = w.Enqueue(id)
		}
	}
	return nil
}
func (w *Worker) Enqueue(id int64) error {
	w.queueMu.Lock()
	defer w.queueMu.Unlock()
	if w.enqueued[id] {
		return nil
	}
	select {
	case w.Queue <- id:
		w.enqueued[id] = true
		return nil
	default:
		return fmt.Errorf("deployment queue is full; try again later")
	}
}

func (w *Worker) run(parent context.Context, deploymentID int64) {
	ctx, cancel := context.WithTimeout(parent, time.Duration(w.Cfg.MaxBuildMinutes)*time.Minute)
	defer cancel()
	_, _ = w.DB.Exec(`UPDATE deployments SET status='running', started_at=? WHERE id=?`, now(), deploymentID)
	rows, err := w.DB.Query(`SELECT d.id,d.app_id,d.commit_sha,a.name,a.slug,a.repo_id,a.branch,a.dockerfile,a.container_port,a.host_port,a.network_mode,a.health_path,a.domain,a.env_enc,a.current_image,r.provider,r.clone_url,r.username,r.token_enc FROM deployments d JOIN apps a ON a.id=d.app_id JOIN repositories r ON r.id=a.repo_id WHERE d.id=?`, deploymentID)
	if err != nil || len(rows) == 0 {
		w.finish(deploymentID, "failed", "deployment or linked app/repository not found: "+fmt.Sprint(err))
		return
	}
	r := rows[0]
	appID := intVal(r["app_id"])
	appName := strVal(r["name"])
	slug := strVal(r["slug"])
	branch := strVal(r["branch"])
	dockerfile := strVal(r["dockerfile"])
	containerPort := int(intVal(r["container_port"]))
	hostPort := int(intVal(r["host_port"]))
	networkMode := strVal(r["network_mode"])
	healthPath := strVal(r["health_path"])
	domain := strVal(r["domain"])
	previousImage := strVal(r["current_image"])
	cloneURL := strVal(r["clone_url"])
	provider := strVal(r["provider"])
	username := strVal(r["username"])
	token, err := security.Decrypt(w.Key, strVal(r["token_enc"]))
	if err != nil {
		w.finish(deploymentID, "failed", "cannot decrypt repository credential: "+err.Error())
		return
	}
	if branch == "" || !validBranch(branch) {
		w.finish(deploymentID, "failed", "invalid branch name")
		return
	}
	if !validRepoURL(cloneURL) {
		w.finish(deploymentID, "failed", "repository URL must use HTTP or HTTPS; SSH and local paths are not enabled")
		return
	}
	workRoot := filepath.Join(w.Cfg.DataDir, "work")
	if err := os.MkdirAll(workRoot, 0700); err != nil {
		w.finish(deploymentID, "failed", "create work directory: "+err.Error())
		return
	}
	workDir, err := os.MkdirTemp(workRoot, slug+"-")
	if err != nil {
		w.finish(deploymentID, "failed", "create build workspace: "+err.Error())
		return
	}
	defer os.RemoveAll(workDir)
	cloneDir := filepath.Join(workDir, "src")
	log := func(s string) { w.appendLog(deploymentID, s) }
	log("==> Cloning repository " + cloneURL + " [branch " + branch + "]")
	cmd := exec.CommandContext(ctx, w.Cfg.GitBinary, "clone", "--depth", "1", "--single-branch", "--branch", branch, cloneURL, cloneDir)
	if token != "" {
		if username == "" {
			if provider == "github" {
				username = "x-access-token"
			} else {
				username = "git"
			}
		}
		auth := base64.StdEncoding.EncodeToString([]byte(username + ":" + token))
		cmd.Env = append(os.Environ(), "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http.extraheader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+auth, "GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false", "GIT_TERMINAL_PROMPT=0")
	} else {
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	}
	out, err := cmd.CombinedOutput()
	if len(out) > 0 {
		log(strings.TrimSpace(string(out)))
	}
	if err != nil {
		w.finish(deploymentID, "failed", "git clone failed: "+err.Error())
		return
	}
	if dockerfile == "" {
		dockerfile = "Dockerfile"
	}
	cleanDockerfile := filepath.Clean(dockerfile)
	if cleanDockerfile == "." || strings.HasPrefix(cleanDockerfile, "..") || filepath.IsAbs(cleanDockerfile) {
		w.finish(deploymentID, "failed", "Dockerfile path must remain inside the repository")
		return
	}
	dockerfilePath, err := filepath.EvalSymlinks(filepath.Join(cloneDir, cleanDockerfile))
	if err != nil {
		w.finish(deploymentID, "failed", "Dockerfile not found or invalid: "+cleanDockerfile)
		return
	}
	relDockerfile, err := filepath.Rel(cloneDir, dockerfilePath)
	if err != nil || relDockerfile == ".." || strings.HasPrefix(relDockerfile, ".."+string(filepath.Separator)) {
		w.finish(deploymentID, "failed", "Dockerfile symlink must resolve inside the repository")
		return
	}
	cleanDockerfile = relDockerfile
	commitOut, _ := exec.CommandContext(ctx, w.Cfg.GitBinary, "-C", cloneDir, "rev-parse", "HEAD").Output()
	commit := strings.TrimSpace(string(commitOut))
	if len(commit) > 12 {
		commit = commit[:12]
	}
	if commit == "" {
		commit = fmt.Sprintf("build-%d", time.Now().Unix())
	}
	image := fmt.Sprintf("localhost/podploy-%s:%s", slug, commit)
	log("==> Building image " + image)
	buildOut, buildErr := w.Podman.RunWithEnv(ctx, time.Duration(w.Cfg.MaxBuildMinutes)*time.Minute, []string{"REGISTRY_AUTH_FILE=" + filepath.Join(w.Cfg.DataDir, "containers-auth.json")}, "build", "--pull=missing", "--file", cleanDockerfile, "--tag", image, cloneDir)
	if strings.TrimSpace(buildOut) != "" {
		log(strings.TrimSpace(buildOut))
	}
	if buildErr != nil {
		w.finish(deploymentID, "failed", "image build failed: "+buildErr.Error())
		return
	}
	if err := w.writeEnvFile(slug, strVal(r["env_enc"])); err != nil {
		w.finish(deploymentID, "failed", "write application environment: "+err.Error())
		return
	}
	quadletPath := w.quadletPath(slug)
	if err := os.MkdirAll(filepath.Dir(quadletPath), 0700); err != nil {
		w.finish(deploymentID, "failed", err.Error())
		return
	}
	oldBytes, _ := os.ReadFile(quadletPath)
	content := w.appQuadlet(slug, appName, image, hostPort, containerPort, networkMode)
	if err := os.WriteFile(quadletPath, []byte(content), 0600); err != nil {
		w.finish(deploymentID, "failed", "write Quadlet: "+err.Error())
		return
	}
	log("==> Applying rootless systemd Quadlet")
	if _, err := exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "daemon-reload").CombinedOutput(); err != nil {
		w.restoreQuadlet(quadletPath, oldBytes)
		w.finish(deploymentID, "failed", "systemd daemon-reload failed: "+err.Error())
		return
	}
	unit := "podploy-app-" + slug + ".service"
	startOut, startErr := exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "restart", unit).CombinedOutput()
	if len(startOut) > 0 {
		log(strings.TrimSpace(string(startOut)))
	}
	if startErr != nil {
		w.restoreQuadlet(quadletPath, oldBytes)
		_, _ = exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "daemon-reload").CombinedOutput()
		if previousImage != "" {
			_, _ = exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "restart", unit).CombinedOutput()
		}
		w.finish(deploymentID, "failed", "application service failed to start: "+startErr.Error())
		return
	}
	if healthPath != "" {
		if !strings.HasPrefix(healthPath, "/") {
			healthPath = "/" + healthPath
		}
		if !w.waitHealthy(ctx, hostPort, healthPath, 45*time.Second) {
			w.restoreQuadlet(quadletPath, oldBytes)
			_, _ = exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "daemon-reload").CombinedOutput()
			if previousImage != "" {
				_, _ = exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "restart", unit).CombinedOutput()
			}
			w.finish(deploymentID, "failed", "health check failed; previous Quadlet restored where available")
			return
		}
	}
	_, _ = w.DB.Exec(`UPDATE apps SET current_image=?, status='running', updated_at=? WHERE id=?`, image, now(), appID)
	_, _ = w.DB.Exec(`UPDATE deployments SET status='success', commit_sha=?, image_tag=?, previous_image=?, finished_at=? WHERE id=?`, commit, image, previousImage, now(), deploymentID)
	w.appendLog(deploymentID, "==> Deployment completed successfully")
	_ = domain
	if w.Notify != nil {
		w.Notify(fmt.Sprintf("Podploy: %s deployed successfully (%s)", appName, commit))
	}
}

func (w *Worker) appendLog(id int64, line string) {
	_, _ = w.DB.Exec(`UPDATE deployments SET log_text=substr(log_text || ?, -200000) WHERE id=?`, line+"\n", id)
	if w.OnEvent != nil {
		w.OnEvent("deployment.log", map[string]any{"deployment_id": id, "line": line})
	}
}
func (w *Worker) finish(id int64, status, message string) {
	w.appendLog(id, "ERROR: "+message)
	_, _ = w.DB.Exec(`UPDATE deployments SET status=?, finished_at=? WHERE id=?`, status, now(), id)
	if w.OnEvent != nil {
		w.OnEvent("deployment.status", map[string]any{"deployment_id": id, "status": status, "message": message})
	}
	if w.Notify != nil {
		w.Notify("Podploy deployment " + status + ": " + message)
	}
}
func (w *Worker) writeEnvFile(slug, encrypted string) error {
	env := ""
	if encrypted != "" {
		v, err := security.Decrypt(w.Key, encrypted)
		if err != nil {
			return err
		}
		env = v
	}
	dir := filepath.Join(w.Cfg.DataDir, "apps", slug)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "app.env"), []byte(env), 0600)
}
func (w *Worker) appQuadlet(slug, name, image string, hostPort, containerPort int, networkMode string) string {
	if len(name) > 80 {
		name = name[:80]
	}
	envFile := filepath.Join(w.Cfg.DataDir, "apps", slug, "app.env")
	portLine := fmt.Sprintf("PublishPort=127.0.0.1:%d:%d\n", hostPort, containerPort)
	if networkMode == "host" {
		portLine = "Network=host\n"
	}
	return fmt.Sprintf("[Unit]\nDescription=Podploy application %s\nAfter=network-online.target\nWants=network-online.target\n\n[Container]\nImage=%s\nContainerName=podploy-app-%s\n%sEnvironmentFile=%s\n\n[Service]\nRestart=always\nTimeoutStartSec=900\n\n[Install]\nWantedBy=default.target\n", name, image, slug, portLine, envFile)
}
func (w *Worker) quadletPath(slug string) string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "containers", "systemd", "podploy-app-"+slug+".container")
}
func (w *Worker) restoreQuadlet(path string, old []byte) {
	if len(old) == 0 {
		_ = os.Remove(path)
	} else {
		_ = os.WriteFile(path, old, 0600)
	}
}
func (w *Worker) waitHealthy(ctx context.Context, port int, path string, timeout time.Duration) bool {
	until := time.Now().Add(timeout)
	for time.Now().Before(until) {
		reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		req, _ := httpNewRequest(reqCtx, port, path)
		cancel()
		if req {
			return true
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(2 * time.Second):
		}
	}
	return false
}
func httpNewRequest(ctx context.Context, port int, path string) (bool, error) {
	// Kept in a tiny helper so deployment health checks do not share the dashboard's HTTP client.
	return healthRequest(ctx, fmt.Sprintf("http://127.0.0.1:%d%s", port, path))
}
func validBranch(s string) bool {
	if strings.HasPrefix(s, "-") || strings.Contains(s, "..") || strings.ContainsAny(s, " ~^:?*[\\\x00") {
		return false
	}
	return regexp.MustCompile(`^[A-Za-z0-9._/-]+$`).MatchString(s)
}
func validRepoURL(s string) bool {
	u, e := url.Parse(s)
	return e == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != "" && u.User == nil && u.Fragment == "" && u.RawQuery == ""
}
func now() string { return time.Now().UTC().Format(time.RFC3339) }
func strVal(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}
func intVal(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	case float64:
		return int64(n)
	default:
		return 0
	}
}
