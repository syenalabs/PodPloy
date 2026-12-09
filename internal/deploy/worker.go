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
	"github.com/syenalabs/podploy/internal/gitauth"
	"github.com/syenalabs/podploy/internal/podman"
	"github.com/syenalabs/podploy/internal/store"
)

type Worker struct {
	DB       *store.DB
	Cfg      config.Config
	Podman   podman.Client
	Key      []byte
	Git      *gitauth.Service
	Queue    chan int64
	Notify   func(string)
	OnEvent  func(string, any)
	queueMu  sync.Mutex
	enqueued map[int64]bool
}

func NewWorker(db *store.DB, cfg config.Config, pc podman.Client, key []byte) *Worker {
	return &Worker{DB: db, Cfg: cfg, Podman: pc, Key: key, Git: gitauth.New(db, key), Queue: make(chan int64, cfg.WorkerQueueSize), enqueued: make(map[int64]bool)}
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
	rows, err := w.DB.Query(`SELECT app_id FROM deployments WHERE id=?`, deploymentID)
	if err != nil || len(rows) == 0 {
		w.finish(deploymentID, "failed", "deployment not found: "+fmt.Sprint(err))
		return
	}
	spec, err := LoadSpec(w.DB, w.Key, intVal(rows[0]["app_id"]))
	if err != nil {
		w.finish(deploymentID, "failed", "load application settings: "+err.Error())
		return
	}
	if err := spec.Normalize(); err != nil {
		w.finish(deploymentID, "failed", "application settings: "+err.Error())
		return
	}
	log := func(s string) { w.appendLog(deploymentID, s) }
	var image, commit string
	if spec.SourceType == SourceImage {
		image, commit, err = w.pullImage(ctx, spec, log)
	} else {
		image, commit, err = w.buildFromGit(ctx, spec, log)
	}
	if err != nil {
		w.finish(deploymentID, "failed", err.Error())
		return
	}
	if err := w.applyImage(ctx, spec, image, log); err != nil {
		w.finish(deploymentID, "failed", err.Error())
		return
	}
	_, _ = w.DB.Exec(`UPDATE apps SET current_image=?, status='running', updated_at=? WHERE id=?`, image, now(), spec.ID)
	_, _ = w.DB.Exec(`UPDATE deployments SET status='success', commit_sha=?, image_tag=?, previous_image=?, finished_at=? WHERE id=?`, commit, image, spec.CurrentImage, now(), deploymentID)
	w.appendLog(deploymentID, "==> Deployment completed successfully")
	if w.OnEvent != nil {
		w.OnEvent("deployment.status", map[string]any{"deployment_id": deploymentID, "status": "success", "app": spec.Name})
	}
	if w.Notify != nil {
		w.Notify(fmt.Sprintf("Podploy: %s deployed successfully (%s)", spec.Name, commit))
	}
}

// buildFromGit clones the app's repository and builds its Dockerfile.
// It returns the local image tag and the short commit it was built from.
func (w *Worker) buildFromGit(ctx context.Context, spec AppSpec, log func(string)) (string, string, error) {
	repo, err := w.DB.Query(`SELECT clone_url FROM repositories WHERE id=?`, spec.RepoID)
	if err != nil || len(repo) == 0 {
		return "", "", fmt.Errorf("linked repository not found")
	}
	cloneURL := strVal(repo[0]["clone_url"])
	if w.Git == nil {
		w.Git = gitauth.New(w.DB, w.Key)
	}
	username, token, err := w.Git.RepoCredentials(ctx, spec.RepoID)
	if err != nil {
		return "", "", fmt.Errorf("repository credentials: %w", err)
	}
	if !validRepoURL(cloneURL) {
		return "", "", fmt.Errorf("repository URL must use HTTP or HTTPS; SSH and local paths are not enabled")
	}
	workRoot := filepath.Join(w.Cfg.DataDir, "work")
	if err := os.MkdirAll(workRoot, 0700); err != nil {
		return "", "", fmt.Errorf("create work directory: %w", err)
	}
	workDir, err := os.MkdirTemp(workRoot, spec.Slug+"-")
	if err != nil {
		return "", "", fmt.Errorf("create build workspace: %w", err)
	}
	defer os.RemoveAll(workDir)
	cloneDir := filepath.Join(workDir, "src")
	log("==> Cloning repository " + cloneURL + " [branch " + spec.Branch + "]")
	cmd := exec.CommandContext(ctx, w.Cfg.GitBinary, "clone", "--depth", "1", "--single-branch", "--branch", spec.Branch, cloneURL, cloneDir)
	if token != "" {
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
		return "", "", fmt.Errorf("git clone failed: %w", err)
	}
	dockerfile, err := resolveInside(cloneDir, spec.Dockerfile)
	if err != nil {
		return "", "", fmt.Errorf("Dockerfile %s: %w", spec.Dockerfile, err)
	}
	contextDir, err := resolveInside(cloneDir, spec.BuildContext)
	if err != nil {
		return "", "", fmt.Errorf("build context %s: %w", spec.BuildContext, err)
	}
	commitOut, _ := exec.CommandContext(ctx, w.Cfg.GitBinary, "-C", cloneDir, "rev-parse", "HEAD").Output()
	commit := strings.TrimSpace(string(commitOut))
	if len(commit) > 12 {
		commit = commit[:12]
	}
	if commit == "" {
		commit = fmt.Sprintf("build-%d", time.Now().Unix())
	}
	image := fmt.Sprintf("localhost/podploy-%s:%s", spec.Slug, commit)
	log("==> Building image " + image + " from " + spec.Dockerfile + " (context " + spec.BuildContext + ")")
	args := append([]string{"build", "--pull=missing", "--file", filepath.Join(cloneDir, dockerfile), "--tag", image}, spec.BuildArgFlags()...)
	args = append(args, filepath.Join(cloneDir, contextDir))
	buildOut, buildErr := w.Podman.RunWithEnv(ctx, time.Duration(w.Cfg.MaxBuildMinutes)*time.Minute, []string{"REGISTRY_AUTH_FILE=" + w.authFile()}, args...)
	if strings.TrimSpace(buildOut) != "" {
		log(strings.TrimSpace(buildOut))
	}
	if buildErr != nil {
		return "", "", fmt.Errorf("image build failed: %w", buildErr)
	}
	return image, commit, nil
}

// pullImage pulls a registry image and pins it under a local tag named after
// its image ID, so rollback can return to exactly this image later even if the
// registry tag (such as :latest) moves.
func (w *Worker) pullImage(ctx context.Context, spec AppSpec, log func(string)) (string, string, error) {
	env := []string{"REGISTRY_AUTH_FILE=" + w.authFile()}
	log("==> Pulling image " + spec.Image)
	out, err := w.Podman.RunWithEnv(ctx, 30*time.Minute, env, "pull", spec.Image)
	if strings.TrimSpace(out) != "" {
		log(strings.TrimSpace(out))
	}
	if err != nil {
		return "", "", fmt.Errorf("image pull failed: %w", err)
	}
	idOut, err := w.Podman.RunWithEnv(ctx, time.Minute, env, "image", "inspect", "--format", "{{.Id}}", spec.Image)
	id := strings.TrimPrefix(strings.TrimSpace(idOut), "sha256:")
	if err != nil || len(id) < 12 {
		return "", "", fmt.Errorf("inspect pulled image: %v %s", err, strings.TrimSpace(idOut))
	}
	id = id[:12]
	pinned := fmt.Sprintf("localhost/podploy-%s:img-%s", spec.Slug, id)
	if out, err := w.Podman.RunWithEnv(ctx, time.Minute, env, "tag", spec.Image, pinned); err != nil {
		return "", "", fmt.Errorf("tag image: %v %s", err, strings.TrimSpace(out))
	}
	log("==> Pinned " + spec.Image + " as " + pinned)
	return pinned, id, nil
}

// ApplyImage writes the app's environment file and Quadlet for image and
// restarts the service, restoring the previous Quadlet if it fails. Rollback
// and "apply settings" use it without rebuilding.
func (w *Worker) ApplyImage(ctx context.Context, appID int64, image string) error {
	spec, err := LoadSpec(w.DB, w.Key, appID)
	if err != nil {
		return err
	}
	if err := spec.Normalize(); err != nil {
		return err
	}
	if image == "" {
		image = spec.CurrentImage
	}
	if image == "" {
		return fmt.Errorf("this application has not been deployed yet; deploy it first")
	}
	return w.applyImage(ctx, spec, image, func(string) {})
}

func (w *Worker) applyImage(ctx context.Context, spec AppSpec, image string, log func(string)) error {
	if err := w.writeEnvFile(spec.Slug, spec.Env); err != nil {
		return fmt.Errorf("write application environment: %w", err)
	}
	quadletPath := w.quadletPath(spec.Slug)
	if err := os.MkdirAll(filepath.Dir(quadletPath), 0700); err != nil {
		return err
	}
	for _, v := range spec.Volumes {
		if src := strings.SplitN(v, ":", 2)[0]; strings.HasPrefix(src, "/") {
			if err := os.MkdirAll(src, 0750); err != nil {
				log("WARNING: could not create host directory " + src + ": " + err.Error())
			}
		}
	}
	oldBytes, _ := os.ReadFile(quadletPath)
	content := spec.Quadlet(image, w.envFilePath(spec.Slug))
	if err := os.WriteFile(quadletPath, []byte(content), 0600); err != nil {
		return fmt.Errorf("write Quadlet: %w", err)
	}
	log("==> Applying rootless systemd Quadlet")
	if out, err := exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "daemon-reload").CombinedOutput(); err != nil {
		w.restoreQuadlet(quadletPath, oldBytes)
		return fmt.Errorf("systemd daemon-reload failed: %v %s", err, strings.TrimSpace(string(out)))
	}
	unit := "podploy-app-" + spec.Slug + ".service"
	restorePrevious := func() {
		w.restoreQuadlet(quadletPath, oldBytes)
		_, _ = exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "daemon-reload").CombinedOutput()
		if len(oldBytes) > 0 {
			_, _ = exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "restart", unit).CombinedOutput()
		}
	}
	startOut, startErr := exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "restart", unit).CombinedOutput()
	if len(startOut) > 0 {
		log(strings.TrimSpace(string(startOut)))
	}
	if startErr != nil {
		restorePrevious()
		return fmt.Errorf("application service failed to start: %w", startErr)
	}
	if spec.HealthPath != "" {
		if !w.waitHealthy(ctx, spec.HostPort, spec.HealthPath, 45*time.Second) {
			restorePrevious()
			return fmt.Errorf("health check failed; previous Quadlet restored where available")
		}
	}
	return nil
}

// resolveInside resolves rel (following symlinks) and requires the result to
// stay inside root. It returns the path relative to root.
func resolveInside(root, rel string) (string, error) {
	if !insideRepo(rel) {
		return "", fmt.Errorf("must be a relative path inside the repository")
	}
	real, err := filepath.EvalSymlinks(filepath.Join(root, filepath.Clean(rel)))
	if err != nil {
		return "", fmt.Errorf("not found in the repository")
	}
	realRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	out, err := filepath.Rel(realRoot, real)
	if err != nil || out == ".." || strings.HasPrefix(out, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("must resolve inside the repository")
	}
	return out, nil
}

func (w *Worker) authFile() string { return filepath.Join(w.Cfg.DataDir, "containers-auth.json") }
func (w *Worker) envFilePath(slug string) string {
	return filepath.Join(w.Cfg.DataDir, "apps", slug, "app.env")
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
func (w *Worker) writeEnvFile(slug string, env map[string]string) error {
	text, err := FormatEnvFile(env)
	if err != nil {
		return err
	}
	dir := filepath.Join(w.Cfg.DataDir, "apps", slug)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "app.env"), []byte(text), 0600)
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
