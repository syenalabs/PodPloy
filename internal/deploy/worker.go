package deploy

import (
	"bufio"
	"context"
	"encoding/base64"
	"fmt"
	"io"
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
	// SettleDelay is how long a fresh release must stay active before it
	// counts as started (default 5s).
	SettleDelay  time.Duration
	runMu        sync.Mutex
	running      map[int64]context.CancelFunc
	userCanceled map[int64]bool
}

func NewWorker(db *store.DB, cfg config.Config, pc podman.Client, key []byte) *Worker {
	return &Worker{DB: db, Cfg: cfg, Podman: pc, Key: key, Git: gitauth.New(db, key), Queue: make(chan int64, cfg.WorkerQueueSize), enqueued: make(map[int64]bool), running: map[int64]context.CancelFunc{}, userCanceled: map[int64]bool{}}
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

// Cancel stops a deployment that is queued, scheduled, waiting for approval
// or running. It reports whether anything was canceled.
func (w *Worker) Cancel(id int64) bool {
	changed, _ := w.DB.Exec(`UPDATE deployments SET status='canceled',finished_at=? WHERE id=? AND status IN ('queued','scheduled','waiting_approval')`, now(), id)
	if changed > 0 {
		w.appendLog(id, "==> Canceled before it started")
		w.event("deployment.status", map[string]any{"deployment_id": id, "status": "canceled"})
		return true
	}
	w.runMu.Lock()
	cancel, ok := w.running[id]
	if ok {
		w.userCanceled[id] = true
	}
	w.runMu.Unlock()
	if ok {
		cancel()
	}
	return ok
}

func (w *Worker) event(kind string, data map[string]any) {
	if w.OnEvent != nil {
		w.OnEvent(kind, data)
	}
}

func (w *Worker) setStage(id int64, stage string) {
	_, _ = w.DB.Exec(`UPDATE deployments SET stage=? WHERE id=?`, stage, id)
	w.event("deployment.stage", map[string]any{"deployment_id": id, "stage": stage})
}

func (w *Worker) run(parent context.Context, deploymentID int64) {
	// Claim the job; it may have been canceled or superseded while queued.
	claimed, err := w.DB.Exec(`UPDATE deployments SET status='running', started_at=?, stage='prepare' WHERE id=? AND status='queued'`, now(), deploymentID)
	if err != nil || claimed == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(w.Cfg.MaxBuildMinutes)*time.Minute)
	defer cancel()
	w.runMu.Lock()
	w.running[deploymentID] = cancel
	w.runMu.Unlock()
	defer func() {
		w.runMu.Lock()
		delete(w.running, deploymentID)
		delete(w.userCanceled, deploymentID)
		w.runMu.Unlock()
	}()
	started := time.Now()
	logger := newDeployLog(w, deploymentID)
	defer logger.Close()
	log := logger.Line
	fail := func(msg string) {
		logger.Close()
		status := "failed"
		w.runMu.Lock()
		if w.userCanceled[deploymentID] {
			status, msg = "canceled", "canceled by the administrator"
		}
		w.runMu.Unlock()
		if status == "failed" && ctx.Err() == context.DeadlineExceeded {
			msg += fmt.Sprintf(" (deployment exceeded the %d minute limit)", w.Cfg.MaxBuildMinutes)
		}
		w.finish(deploymentID, status, msg)
	}
	rows, err := w.DB.Query(`SELECT app_id,requested_commit FROM deployments WHERE id=?`, deploymentID)
	if err != nil || len(rows) == 0 {
		fail("deployment not found: " + fmt.Sprint(err))
		return
	}
	spec, err := LoadSpec(w.DB, w.Key, intVal(rows[0]["app_id"]))
	if err != nil {
		fail("load application settings: " + err.Error())
		return
	}
	if err := spec.Normalize(); err != nil {
		fail("application settings: " + err.Error())
		return
	}
	requested := strVal(rows[0]["requested_commit"])
	log(fmt.Sprintf("==> Deployment #%d of %s started at %s", deploymentID, spec.Name, started.UTC().Format(time.RFC3339)))
	var image string
	var commit commitInfo
	if spec.SourceType == SourceImage {
		w.setStage(deploymentID, "pull")
		var id string
		image, id, err = w.pullImage(ctx, spec, log)
		commit = commitInfo{SHA: id}
	} else {
		image, commit, err = w.buildFromGit(ctx, deploymentID, spec, requested, log)
	}
	if err != nil {
		fail(err.Error())
		return
	}
	_, _ = w.DB.Exec(`UPDATE deployments SET commit_sha=?,commit_message=?,commit_author=?,image_tag=? WHERE id=?`, commit.SHA, commit.Message, commit.Author, image, deploymentID)
	w.setStage(deploymentID, "release")
	if err := w.applyImageStaged(ctx, deploymentID, spec, image, log); err != nil {
		fail(err.Error())
		return
	}
	logger.Close()
	duration := time.Since(started).Round(time.Second)
	_, _ = w.DB.Exec(`UPDATE apps SET current_image=?, status='running', updated_at=? WHERE id=?`, image, now(), spec.ID)
	_, _ = w.DB.Exec(`UPDATE deployments SET status='success', stage='done', previous_image=?, finished_at=? WHERE id=?`, spec.CurrentImage, now(), deploymentID)
	w.appendLog(deploymentID, fmt.Sprintf("==> Deployment completed successfully in %s", duration))
	w.event("deployment.status", map[string]any{"deployment_id": deploymentID, "status": "success", "app": spec.Name, "app_id": spec.ID})
	if pruned := w.pruneImages(spec); len(pruned) > 0 {
		w.appendLog(deploymentID, "==> Removed old release images: "+strings.Join(pruned, ", "))
	}
	if w.Notify != nil {
		msg := fmt.Sprintf("✅ %s deployed successfully in %s", spec.Name, duration)
		if commit.SHA != "" {
			msg += "\nCommit: " + short(commit.SHA)
			if commit.Message != "" {
				msg += " " + commit.Message
			}
		}
		if commit.Author != "" {
			msg += "\nAuthor: " + commit.Author
		}
		msg += w.dashboardLink(spec.ID)
		w.Notify(msg)
	}
}

func (w *Worker) dashboardLink(appID int64) string {
	if w.Cfg.PublicURL == "" {
		return ""
	}
	return fmt.Sprintf("\n%s/#app/%d", strings.TrimRight(w.Cfg.PublicURL, "/"), appID)
}

type commitInfo struct{ SHA, Message, Author string }

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// gitEnv returns the environment for git commands, carrying credentials in
// an HTTP header rather than the URL or the command line.
func gitEnv(username, token string) []string {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if token != "" {
		auth := base64.StdEncoding.EncodeToString([]byte(username + ":" + token))
		env = append(env, "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http.extraheader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+auth, "GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false")
	}
	return env
}

var shaRe = regexp.MustCompile(`^[0-9a-f]{7,40}$`)

// buildFromGit clones the app's repository (the branch tip, or a requested
// commit) and builds it. It returns the local image tag and the commit.
func (w *Worker) buildFromGit(ctx context.Context, deploymentID int64, spec AppSpec, requested string, log func(string)) (string, commitInfo, error) {
	w.setStage(deploymentID, "clone")
	repo, err := w.DB.Query(`SELECT clone_url FROM repositories WHERE id=?`, spec.RepoID)
	if err != nil || len(repo) == 0 {
		return "", commitInfo{}, fmt.Errorf("linked repository not found")
	}
	cloneURL := strVal(repo[0]["clone_url"])
	if w.Git == nil {
		w.Git = gitauth.New(w.DB, w.Key)
	}
	username, token, err := w.Git.RepoCredentials(ctx, spec.RepoID)
	if err != nil {
		return "", commitInfo{}, fmt.Errorf("repository credentials: %w", err)
	}
	if !validRepoURL(cloneURL) {
		return "", commitInfo{}, fmt.Errorf("repository URL must use HTTP or HTTPS; SSH and local paths are not enabled")
	}
	workRoot := filepath.Join(w.Cfg.DataDir, "work")
	if err := os.MkdirAll(workRoot, 0700); err != nil {
		return "", commitInfo{}, fmt.Errorf("create work directory: %w", err)
	}
	workDir, err := os.MkdirTemp(workRoot, spec.Slug+"-")
	if err != nil {
		return "", commitInfo{}, fmt.Errorf("create build workspace: %w", err)
	}
	defer os.RemoveAll(workDir)
	cloneDir := filepath.Join(workDir, "src")
	env := gitEnv(username, token)
	git := func(dir string, args ...string) error {
		cmd := exec.CommandContext(ctx, w.Cfg.GitBinary, args...)
		cmd.Dir = dir
		cmd.Env = env
		return runStreaming(cmd, log)
	}
	if requested != "" {
		if !shaRe.MatchString(requested) {
			return "", commitInfo{}, fmt.Errorf("invalid commit %q", requested)
		}
		log("==> Fetching commit " + short(requested) + " from " + cloneURL)
		if len(requested) == 40 {
			if err := os.MkdirAll(cloneDir, 0700); err != nil {
				return "", commitInfo{}, err
			}
			for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", cloneURL}, {"fetch", "--depth", "1", "origin", requested}, {"checkout", "-q", "--detach", "FETCH_HEAD"}} {
				if err := git(cloneDir, args...); err != nil {
					return "", commitInfo{}, fmt.Errorf("git %s failed: %w", args[0], err)
				}
			}
		} else {
			// An abbreviated SHA cannot be fetched directly; clone the branch
			// history and check the commit out.
			if err := git(workDir, "clone", "--single-branch", "--branch", spec.Branch, cloneURL, cloneDir); err != nil {
				return "", commitInfo{}, fmt.Errorf("git clone failed: %w", err)
			}
			if err := git(cloneDir, "checkout", "-q", "--detach", requested); err != nil {
				return "", commitInfo{}, fmt.Errorf("commit %s is not on branch %s: %w", requested, spec.Branch, err)
			}
		}
	} else {
		log("==> Cloning " + cloneURL + " (branch " + spec.Branch + ")")
		if err := git(workDir, "clone", "--depth", "1", "--single-branch", "--branch", spec.Branch, cloneURL, cloneDir); err != nil {
			return "", commitInfo{}, fmt.Errorf("git clone failed: %w", err)
		}
	}
	commit := commitInfo{}
	if out, err := exec.CommandContext(ctx, w.Cfg.GitBinary, "-C", cloneDir, "log", "-1", "--format=%H%x00%an%x00%s").Output(); err == nil {
		parts := strings.SplitN(strings.TrimSpace(string(out)), "\x00", 3)
		if len(parts) == 3 {
			commit = commitInfo{SHA: parts[0], Author: parts[1], Message: parts[2]}
			if len(commit.Message) > 300 {
				commit.Message = commit.Message[:300]
			}
		}
	}
	tag := short(commit.SHA)
	if tag == "" {
		tag = fmt.Sprintf("build-%d", time.Now().Unix())
	} else {
		log(fmt.Sprintf("==> Commit %s by %s: %s", tag, commit.Author, commit.Message))
	}
	contextDir, err := resolveInside(cloneDir, spec.BuildContext)
	if err != nil {
		return "", commit, fmt.Errorf("build context %s: %w", spec.BuildContext, err)
	}
	var dockerfilePath string
	if spec.BuildType == BuildStatic {
		dockerfilePath = filepath.Join(workDir, "Dockerfile.podploy-static")
		if err := os.WriteFile(dockerfilePath, []byte(StaticDockerfile(w.Cfg.CaddyImage, spec.ContainerPort)), 0600); err != nil {
			return "", commit, err
		}
		log("==> Static site: serving " + spec.BuildContext + " with Caddy on port " + fmt.Sprint(spec.ContainerPort))
	} else if dockerfile, derr := resolveInside(cloneDir, spec.Dockerfile); derr == nil {
		dockerfilePath = filepath.Join(cloneDir, dockerfile)
		if spec.BuildType == BuildAuto {
			log("==> Using " + spec.Dockerfile + " from the repository")
		}
	} else if spec.BuildType == BuildAuto {
		det, err := DetectBuild(filepath.Join(cloneDir, contextDir), w.Cfg.CaddyImage, spec.ContainerPort, spec.Command)
		if err != nil {
			return "", commit, err
		}
		dockerfilePath = filepath.Join(workDir, "Dockerfile.podploy-"+det.Kind)
		if err := os.WriteFile(dockerfilePath, []byte(det.Dockerfile), 0600); err != nil {
			return "", commit, err
		}
		log("==> No Dockerfile found; detected " + strings.Join(det.Notes, ", "))
		log("==> Generated Dockerfile:")
		for _, l := range strings.Split(strings.TrimRight(det.Dockerfile, "\n"), "\n") {
			log("    " + l)
		}
	} else {
		return "", commit, fmt.Errorf("Dockerfile %s: %w. Check the Dockerfile path in the app settings, or switch the build type to auto-detect", spec.Dockerfile, derr)
	}
	w.setStage(deploymentID, "build")
	image := fmt.Sprintf("localhost/podploy-%s:%s", spec.Slug, tag)
	log("==> Building image " + image)
	args := append([]string{"build", "--pull=missing", "--file", dockerfilePath, "--tag", image, "--label", "podploy.app=" + spec.Slug}, spec.BuildArgFlags()...)
	args = append(args, filepath.Join(cloneDir, contextDir))
	bin := w.Podman.Binary
	if bin == "" {
		bin = "podman"
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Env = append(os.Environ(), "REGISTRY_AUTH_FILE="+w.authFile())
	buildStart := time.Now()
	if err := runStreaming(cmd, log); err != nil {
		return "", commit, fmt.Errorf("image build failed: %w", err)
	}
	log(fmt.Sprintf("==> Image built in %s", time.Since(buildStart).Round(time.Second)))
	return image, commit, nil
}

// runStreaming runs cmd and passes each line of its combined output to log
// as it is produced.
func runStreaming(cmd *exec.Cmd, log func(string)) error {
	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw
	if err := cmd.Start(); err != nil {
		pw.Close()
		return err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 64*1024), 1024*1024)
		for sc.Scan() {
			// Progress output rewrites the same line with carriage returns;
			// keep only the final state of each line.
			line := sc.Text()
			if i := strings.LastIndexByte(strings.TrimRight(line, "\r"), '\r'); i >= 0 {
				line = line[i+1:]
			}
			log(strings.TrimRight(line, "\r"))
		}
		_, _ = io.Copy(io.Discard, pr)
	}()
	err := cmd.Wait()
	pw.Close()
	<-done
	return err
}

// pullImage pulls a registry image and pins it under a local tag named after
// its image ID, so rollback can return to exactly this image later even if the
// registry tag (such as :latest) moves.
func (w *Worker) pullImage(ctx context.Context, spec AppSpec, log func(string)) (string, string, error) {
	env := []string{"REGISTRY_AUTH_FILE=" + w.authFile()}
	log("==> Pulling image " + spec.Image)
	bin := w.Podman.Binary
	if bin == "" {
		bin = "podman"
	}
	pull := exec.CommandContext(ctx, bin, "pull", spec.Image)
	pull.Env = append(os.Environ(), env...)
	if err := runStreaming(pull, log); err != nil {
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

func (w *Worker) applyImageStaged(ctx context.Context, deploymentID int64, spec AppSpec, image string, log func(string)) error {
	return w.applyImageWith(ctx, spec, image, log, func(st string) { w.setStage(deploymentID, st) })
}

func (w *Worker) applyImage(ctx context.Context, spec AppSpec, image string, log func(string)) error {
	return w.applyImageWith(ctx, spec, image, log, func(string) {})
}

func (w *Worker) applyImageWith(ctx context.Context, spec AppSpec, image string, log func(string), stage func(string)) error {
	stage("release")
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
		w.logUnitTail(ctx, unit, log)
		restorePrevious()
		return fmt.Errorf("application service failed to start: %w", startErr)
	}
	stage("health")
	if spec.HealthPath != "" {
		log(fmt.Sprintf("==> Waiting for http://127.0.0.1:%d%s to answer 2xx/3xx", spec.HostPort, spec.HealthPath))
		if !w.waitHealthy(ctx, spec.HostPort, spec.HealthPath, 60*time.Second) {
			w.logUnitTail(ctx, unit, log)
			restorePrevious()
			return fmt.Errorf("health check failed; the previous release was restored where available")
		}
		log("==> Health check passed")
	}
	// A container that exits right away (bad command, missing env) leaves
	// systemd restarting it. Confirm the unit stays active.
	log("==> Checking that the service stays up")
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(w.settleDelay()):
	}
	if out, _ := exec.CommandContext(ctx, w.Cfg.SystemctlBinary, "--user", "is-active", unit).Output(); strings.TrimSpace(string(out)) != "active" {
		w.logUnitTail(ctx, unit, log)
		restorePrevious()
		return fmt.Errorf("the application exited after starting (service state %q); the previous release was restored where available", strings.TrimSpace(string(out)))
	}
	log("==> Service is running")
	return nil
}

func (w *Worker) settleDelay() time.Duration {
	if w.SettleDelay > 0 {
		return w.SettleDelay
	}
	return 5 * time.Second
}

// logUnitTail copies the last lines of the app container's output into the
// deployment log so a failed start explains itself.
func (w *Worker) logUnitTail(ctx context.Context, unit string, log func(string)) {
	out, err := exec.CommandContext(ctx, "journalctl", "--user", "-u", unit, "-n", "300", "--no-pager", "-o", "cat").CombinedOutput()
	if err != nil {
		return
	}
	lines := usefulServiceOutput(string(out), 40)
	if len(lines) == 0 {
		return
	}
	log("==> Last service output:")
	for _, l := range lines {
		log("    " + l)
	}
}

var (
	podmanEventRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2} \d{2}:\d{2}:\d{2}\.\d+ [+-]\d{4} \S+ m=`)
	containerIDRe = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// usefulServiceOutput drops Podman's event chatter and container IDs from
// journal output, keeping the application's own lines and systemd's verdicts.
func usefulServiceOutput(text string, max int) []string {
	var keep []string
	for _, l := range strings.Split(text, "\n") {
		t := strings.TrimSpace(l)
		if t == "" || podmanEventRe.MatchString(t) || containerIDRe.MatchString(t) {
			continue
		}
		keep = append(keep, t)
	}
	if len(keep) > max {
		keep = keep[len(keep)-max:]
	}
	return keep
}

// pruneImages removes release images of this app beyond the newest
// KeepImages successful ones. The running and previous images are kept.
func (w *Worker) pruneImages(spec AppSpec) []string {
	rows, err := w.DB.Query(`SELECT image_tag FROM deployments WHERE app_id=? AND status='success' AND image_tag!='' ORDER BY id DESC`, spec.ID)
	if err != nil {
		return nil
	}
	keep := map[string]bool{}
	for _, r := range rows {
		if len(keep) >= spec.KeepImages {
			break
		}
		keep[strVal(r["image_tag"])] = true
	}
	cur, _ := w.DB.Query(`SELECT current_image FROM apps WHERE id=?`, spec.ID)
	if len(cur) > 0 {
		keep[strVal(cur[0]["current_image"])] = true
	}
	keep[spec.CurrentImage] = true
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	prefix := "localhost/podploy-" + spec.Slug + ":"
	out, err := w.Podman.Must(ctx, "images", "--format", "{{.Repository}}:{{.Tag}}", "--filter", "reference=localhost/podploy-"+spec.Slug)
	if err != nil {
		return nil
	}
	var removed []string
	for _, ref := range strings.Fields(out) {
		if !strings.HasPrefix(ref, prefix) || keep[ref] {
			continue
		}
		if _, err := w.Podman.Must(ctx, "rmi", ref); err == nil {
			removed = append(removed, strings.TrimPrefix(ref, prefix))
		}
	}
	return removed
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
	prefix := "ERROR: "
	if status == "canceled" {
		prefix = "==> "
	}
	w.appendLog(id, prefix+message)
	_, _ = w.DB.Exec(`UPDATE deployments SET status=?, finished_at=? WHERE id=?`, status, now(), id)
	rows, _ := w.DB.Query(`SELECT a.id,a.name,d.commit_sha FROM deployments d JOIN apps a ON a.id=d.app_id WHERE d.id=?`, id)
	app, appID, commit := "", int64(0), ""
	if len(rows) > 0 {
		app, appID, commit = strVal(rows[0]["name"]), intVal(rows[0]["id"]), strVal(rows[0]["commit_sha"])
	}
	w.event("deployment.status", map[string]any{"deployment_id": id, "status": status, "message": message, "app": app, "app_id": appID})
	if w.Notify != nil && status == "failed" {
		msg := fmt.Sprintf("❌ %s deployment #%d failed: %s", app, id, message)
		if commit != "" {
			msg += "\nCommit: " + short(commit)
		}
		w.Notify(msg + w.dashboardLink(appID))
	}
}

// deployLog buffers log lines for the database (one write per batch, not
// per line) while publishing every line to live viewers immediately.
type deployLog struct {
	w    *Worker
	id   int64
	mu   sync.Mutex
	buf  []string
	last time.Time
	stop chan struct{}
	once sync.Once
}

func newDeployLog(w *Worker, id int64) *deployLog {
	l := &deployLog{w: w, id: id, stop: make(chan struct{})}
	go func() {
		t := time.NewTicker(300 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-l.stop:
				return
			case <-t.C:
				l.flush()
			}
		}
	}()
	return l
}

func (l *deployLog) Line(s string) {
	l.w.event("deployment.log", map[string]any{"deployment_id": l.id, "line": s})
	l.mu.Lock()
	l.buf = append(l.buf, s)
	// Write right away when the log has been quiet, so a viewer that opens
	// the deployment sees everything; batch during bursts of output.
	due := len(l.buf) >= 200 || time.Since(l.last) > 300*time.Millisecond
	l.mu.Unlock()
	if due {
		l.flush()
	}
}

func (l *deployLog) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.buf) == 0 {
		return
	}
	text := strings.Join(l.buf, "\n") + "\n"
	l.buf = l.buf[:0]
	l.last = time.Now()
	_, _ = l.w.DB.Exec(`UPDATE deployments SET log_text=substr(log_text || ?, -200000) WHERE id=?`, text, l.id)
}

// Close flushes buffered lines; it is safe to call more than once.
func (l *deployLog) Close() {
	l.once.Do(func() { close(l.stop) })
	l.flush()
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
