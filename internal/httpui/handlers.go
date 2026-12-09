package httpui

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/syenalabs/podploy/internal/deploy"
	"github.com/syenalabs/podploy/internal/edge"
	"github.com/syenalabs/podploy/internal/notify"
	"github.com/syenalabs/podploy/internal/security"
)

func (s *Server) overview(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	containers, ce := s.Podman.Containers(ctx)
	if ce != nil {
		containers = []map[string]any{}
	}
	info, ie := s.Podman.Info(ctx)
	if ie != nil {
		info = map[string]any{"error": ie.Error()}
	}
	stats, se := s.Podman.Stats(ctx)
	if se != nil {
		stats = []map[string]any{}
	}
	apps, _ := s.DB.Query(`SELECT COUNT(*) AS n FROM apps`)
	running := 0
	for _, c := range containers {
		state := strings.ToLower(str(c["State"]))
		if state == "running" {
			running++
		}
	}
	pending, _ := s.DB.Query(`SELECT COUNT(*) AS n FROM deployments WHERE status IN ('queued','waiting_approval','running')`)
	rootless := s.Podman.CheckRootless(ctx) == nil
	writeJSON(w, 200, map[string]any{"host": hostMetrics(), "podman": map[string]any{"version": podmanVersion(info), "rootless": rootless, "containers": len(containers), "running": running, "stats": stats}, "apps": valueCount(apps), "pending_deployments": valueCount(pending), "build_queue_depth": len(s.Worker.Queue)})
}

var hostMetricMu sync.Mutex
var lastCPUSample struct{ total, idle uint64 }
var lastNetSample struct {
	rx, tx uint64
	at     time.Time
}

func hostMetrics() map[string]any {
	out := map[string]any{"hostname": hostname(), "os": "linux", "arch": runtimeArch(), "cpu_cores": runtime.NumCPU()}
	if b, e := os.ReadFile("/proc/loadavg"); e == nil {
		p := strings.Fields(string(b))
		if len(p) >= 3 {
			out["load_average"] = p[:3]
		}
	}
	if b, e := os.ReadFile("/proc/meminfo"); e == nil {
		var total, available uint64
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 2 {
				continue
			}
			n, _ := strconv.ParseUint(f[1], 10, 64)
			if f[0] == "MemTotal:" {
				total = n * 1024
			}
			if f[0] == "MemAvailable:" {
				available = n * 1024
			}
		}
		out["memory_total_bytes"] = total
		out["memory_available_bytes"] = available
		if total > 0 {
			out["memory_used_percent"] = 100 * float64(total-available) / float64(total)
		}
	}
	var fs syscall.Statfs_t
	if e := syscall.Statfs("/", &fs); e == nil {
		total := fs.Blocks * uint64(fs.Bsize)
		free := fs.Bavail * uint64(fs.Bsize)
		out["disk_total_bytes"] = total
		out["disk_available_bytes"] = free
		if total > 0 {
			out["disk_used_percent"] = 100 * float64(total-free) / float64(total)
		}
	}
	if b, e := os.ReadFile("/proc/uptime"); e == nil {
		p := strings.Fields(string(b))
		if len(p) > 0 {
			out["uptime_seconds"] = p[0]
		}
	}
	var cpuTotal, cpuIdle uint64
	if b, e := os.ReadFile("/proc/stat"); e == nil {
		lines := strings.SplitN(string(b), "\n", 2)
		if len(lines) > 0 {
			f := strings.Fields(lines[0])
			if len(f) > 4 && f[0] == "cpu" {
				for i, v := range f[1:] {
					n, _ := strconv.ParseUint(v, 10, 64)
					cpuTotal += n
					if i == 3 || i == 4 {
						cpuIdle += n
					}
				}
			}
		}
	}
	now := time.Now()
	rx, tx := readNetworkCounters()
	hostMetricMu.Lock()
	if cpuTotal > lastCPUSample.total && lastCPUSample.total > 0 {
		dt := cpuTotal - lastCPUSample.total
		di := cpuIdle - lastCPUSample.idle
		if dt > 0 && di <= dt {
			out["cpu_used_percent"] = 100 * float64(dt-di) / float64(dt)
		}
	}
	lastCPUSample.total, lastCPUSample.idle = cpuTotal, cpuIdle
	if !lastNetSample.at.IsZero() && now.After(lastNetSample.at) {
		seconds := now.Sub(lastNetSample.at).Seconds()
		if seconds > 0 && rx >= lastNetSample.rx && tx >= lastNetSample.tx {
			out["network_rx_bytes_sec"] = float64(rx-lastNetSample.rx) / seconds
			out["network_tx_bytes_sec"] = float64(tx-lastNetSample.tx) / seconds
		}
	}
	lastNetSample.rx, lastNetSample.tx, lastNetSample.at = rx, tx, now
	hostMetricMu.Unlock()
	out["network_rx_bytes_total"], out["network_tx_bytes_total"] = rx, tx
	return out
}

func readNetworkCounters() (uint64, uint64) {
	b, err := os.ReadFile("/proc/net/dev")
	if err != nil {
		return 0, 0
	}
	var rx, tx uint64
	for _, line := range strings.Split(string(b), "\n") {
		name, data, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if name == "lo" || strings.HasPrefix(name, "veth") || strings.HasPrefix(name, "br-") || strings.HasPrefix(name, "docker") || strings.HasPrefix(name, "podman") {
			continue
		}
		f := strings.Fields(data)
		if len(f) < 9 {
			continue
		}
		r, _ := strconv.ParseUint(f[0], 10, 64)
		t, _ := strconv.ParseUint(f[8], 10, 64)
		rx += r
		tx += t
	}
	return rx, tx
}
func hostname() string    { h, _ := os.Hostname(); return h }
func runtimeArch() string { return runtime.GOARCH }
func podmanVersion(info map[string]any) string {
	if v, ok := info["version"].(map[string]any); ok {
		if s, ok := v["Version"].(string); ok {
			return s
		}
	}
	return "available"
}
func valueCount(rows []map[string]any) int64 {
	if len(rows) == 0 {
		return 0
	}
	return iv(rows[0]["n"])
}

func (s *Server) containers(w http.ResponseWriter, r *http.Request) {
	rows, e := s.Podman.Containers(r.Context())
	if e != nil {
		writeError(w, 502, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) containerLogs(w http.ResponseWriter, r *http.Request) {
	id := safeID(r.PathValue("id"))
	if id == "" {
		writeError(w, 400, "invalid container ID")
		return
	}
	tail, _ := strconv.Atoi(r.URL.Query().Get("tail"))
	out, e := s.Podman.Logs(r.Context(), id, tail)
	if e != nil {
		writeError(w, 502, e.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"logs": out})
}
func (s *Server) containerAction(w http.ResponseWriter, r *http.Request) {
	id := safeID(r.PathValue("id"))
	if id == "" {
		writeError(w, 400, "invalid container ID")
		return
	}
	var in struct {
		Action string `json:"action"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	valid := map[string]bool{"start": true, "stop": true, "restart": true, "pause": true, "unpause": true, "remove": true}
	if !valid[in.Action] {
		writeError(w, 400, "unsupported container action")
		return
	}
	args := []string{in.Action, id}
	if in.Action == "remove" {
		args = []string{"rm", "-f", id}
	}
	if in.Action == "stop" {
		args = []string{"stop", "--time", "15", id}
	}
	out, e := s.Podman.Must(r.Context(), args...)
	if e != nil {
		writeError(w, 502, e.Error()+" "+out)
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "container."+in.Action, id, "container lifecycle action")
	writeJSON(w, 200, map[string]any{"ok": true, "output": out})
}
func (s *Server) containerExec(w http.ResponseWriter, r *http.Request) {
	id := safeID(r.PathValue("id"))
	if id == "" {
		writeError(w, 400, "invalid container ID")
		return
	}
	var in struct {
		Argv []string `json:"argv"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	out, e := s.Podman.Exec(r.Context(), id, in.Argv)
	if e != nil {
		writeError(w, 400, e.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"output": out})
}
func (s *Server) images(w http.ResponseWriter, r *http.Request) {
	rows, e := s.Podman.Images(r.Context())
	if e != nil {
		writeError(w, 502, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) imagePull(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Image string `json:"image"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if !validImageRef(in.Image) {
		writeError(w, 400, "invalid image reference")
		return
	}
	out, e := s.Podman.RunWithEnv(r.Context(), 10*time.Minute, []string{"REGISTRY_AUTH_FILE=" + filepath.Join(s.Cfg.DataDir, "containers-auth.json")}, "pull", in.Image)
	if e != nil {
		writeError(w, 502, e.Error()+" "+out)
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "image.pull", in.Image, "pulled image")
	writeJSON(w, 200, map[string]any{"ok": true, "output": out})
}
func (s *Server) imageRemove(w http.ResponseWriter, r *http.Request) {
	ref := r.PathValue("id")
	if ref == "" || strings.ContainsAny(ref, "\x00\n\r") {
		writeError(w, 400, "invalid image reference")
		return
	}
	out, e := s.Podman.Must(r.Context(), "rmi", ref)
	if e != nil {
		writeError(w, 502, e.Error()+" "+out)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) volumes(w http.ResponseWriter, r *http.Request) {
	rows, e := s.Podman.Volumes(r.Context())
	if e != nil {
		writeError(w, 502, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) volumeCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name string `json:"name"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if !validResourceName(in.Name) {
		writeError(w, 400, "invalid volume name")
		return
	}
	out, e := s.Podman.Must(r.Context(), "volume", "create", in.Name)
	if e != nil {
		writeError(w, 502, e.Error()+" "+out)
		return
	}
	writeJSON(w, 201, map[string]any{"ok": true, "name": in.Name})
}
func (s *Server) volumeRemove(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validResourceName(name) {
		writeError(w, 400, "invalid volume name")
		return
	}
	out, e := s.Podman.Must(r.Context(), "volume", "rm", name)
	if e != nil {
		writeError(w, 409, e.Error()+" "+out)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) volumeBackup(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !validResourceName(name) {
		writeError(w, 400, "invalid volume name")
		return
	}
	dir := filepath.Join(s.Cfg.DataDir, "backups")
	_ = os.MkdirAll(dir, 0700)
	stamp := time.Now().UTC().Format("20060102T150405Z")
	path := filepath.Join(dir, "volume-"+name+"-"+stamp+".tar")
	out, e := s.Podman.Must(r.Context(), "volume", "export", name, "--output", path)
	if e != nil {
		writeError(w, 502, e.Error()+" "+out)
		return
	}
	_ = os.Chmod(path, 0600)
	st, _ := os.Stat(path)
	size := int64(0)
	if st != nil {
		size = st.Size()
	}
	res, e := s.DB.Exec(`INSERT INTO backups(kind,resource_name,file_path,size_bytes,status,created_at) VALUES('volume',?,?,?,'success',?)`, name, path, size, now())
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	writeJSON(w, 201, map[string]any{"ok": true, "id": res, "size_bytes": size, "file": filepath.Base(path)})
}
func (s *Server) networks(w http.ResponseWriter, r *http.Request) {
	rows, e := s.Podman.Networks(r.Context())
	if e != nil {
		writeError(w, 502, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) networkCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name   string `json:"name"`
		Driver string `json:"driver"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if !validResourceName(in.Name) {
		writeError(w, 400, "invalid network name")
		return
	}
	args := []string{"network", "create", in.Name}
	if in.Driver != "" {
		if in.Driver != "bridge" && in.Driver != "macvlan" && in.Driver != "ipvlan" {
			writeError(w, 400, "unsupported network driver")
			return
		}
		args = append(args, "--driver", in.Driver)
	}
	out, e := s.Podman.Must(r.Context(), args...)
	if e != nil {
		writeError(w, 502, e.Error()+" "+out)
		return
	}
	writeJSON(w, 201, map[string]any{"ok": true, "output": out})
}
func (s *Server) networkRemove(w http.ResponseWriter, r *http.Request) {
	n := r.PathValue("name")
	if !validResourceName(n) {
		writeError(w, 400, "invalid network name")
		return
	}
	out, e := s.Podman.Must(r.Context(), "network", "rm", n)
	if e != nil {
		writeError(w, 409, e.Error()+" "+out)
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) repositories(w http.ResponseWriter, r *http.Request) {
	rows, e := s.DB.Query(`SELECT id,name,provider,clone_url,default_branch,username,auth_type,full_name,connection_id,CASE WHEN token_enc!='' THEN 1 ELSE 0 END AS has_token,CASE WHEN webhook_secret_enc!='' THEN 1 ELSE 0 END AS has_webhook,created_at FROM repositories ORDER BY id DESC`)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) repositoryCreate(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name          string `json:"name"`
		Provider      string `json:"provider"`
		CloneURL      string `json:"clone_url"`
		DefaultBranch string `json:"default_branch"`
		Username      string `json:"username"`
		Token         string `json:"token"`
		WebhookSecret string `json:"webhook_secret"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 100 {
		writeError(w, 400, "repository name is required (max 100 characters)")
		return
	}
	if in.Provider != "github" && in.Provider != "gitea" {
		writeError(w, 400, "provider must be github or gitea")
		return
	}
	if !validHTTPRepo(in.CloneURL) {
		writeError(w, 400, "repository clone URL must be HTTP(S) without embedded credentials")
		return
	}
	if u, _ := url.Parse(in.CloneURL); u.Scheme == "http" && in.Token != "" {
		writeError(w, 400, "access tokens require an HTTPS repository URL")
		return
	}
	if in.DefaultBranch == "" {
		in.DefaultBranch = "main"
	}
	if !branchNameOK(in.DefaultBranch) {
		writeError(w, 400, "invalid default branch")
		return
	}
	token, err := security.Encrypt(s.Key, in.Token)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	secret, err := security.Encrypt(s.Key, in.WebhookSecret)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	res, err := s.DB.Exec(`INSERT INTO repositories(name,provider,clone_url,default_branch,username,token_enc,webhook_secret_enc,created_at) VALUES(?,?,?,?,?,?,?,?)`, in.Name, in.Provider, in.CloneURL, in.DefaultBranch, in.Username, token, secret, now())
	if err != nil {
		writeError(w, 409, err.Error())
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "repository.create", fmt.Sprint(res), in.Provider+" repository added")
	writeJSON(w, 201, map[string]any{"id": res, "webhook_url": "/webhooks/" + in.Provider + "/" + fmt.Sprint(res)})
}
func (s *Server) repositoryRemove(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	if id == 0 {
		writeError(w, 400, "invalid repository ID")
		return
	}
	used, e := s.DB.Query(`SELECT COUNT(*) AS n FROM apps WHERE repo_id=?`, id)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	if len(used) > 0 && iv(used[0]["n"]) > 0 {
		writeError(w, 409, "repository is still used by one or more applications")
		return
	}
	res, e := s.DB.Exec(`DELETE FROM repositories WHERE id=?`, id)
	if e != nil {
		writeError(w, 409, e.Error())
		return
	}
	if res == 0 {
		writeError(w, 404, "repository not found")
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) repositoryTest(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	rows, e := s.DB.Query(`SELECT clone_url FROM repositories WHERE id=?`, id)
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
	out, err := cmd.CombinedOutput()
	if err != nil {
		writeJSON(w, 502, map[string]any{"ok": false, "error": err.Error(), "output": string(out)})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "branches": strings.Split(strings.TrimSpace(string(out)), "\n")})
}

const appListColumns = `a.id,a.name,a.slug,a.source_type,a.image,a.repo_id,COALESCE(r.name,'') AS repository,a.branch,a.dockerfile,a.build_context,a.container_port,a.host_port,a.publish_address,a.extra_ports,a.network_mode,a.network_name,a.volumes,a.restart_policy,a.memory_limit,a.cpu_limit,a.command,a.health_path,a.domain,a.auto_deploy,a.require_approval,a.current_image,a.status,a.build_type,a.watch_paths,a.keep_images,a.created_at,a.updated_at,CASE WHEN a.deploy_hook_enc!='' THEN 1 ELSE 0 END AS has_deploy_hook,(SELECT d.status FROM deployments d WHERE d.app_id=a.id ORDER BY d.id DESC LIMIT 1) AS last_status,(SELECT d.created_at FROM deployments d WHERE d.app_id=a.id ORDER BY d.id DESC LIMIT 1) AS last_deployed_at,(SELECT d.commit_sha FROM deployments d WHERE d.app_id=a.id AND d.status='success' ORDER BY d.id DESC LIMIT 1) AS running_commit,(SELECT d.commit_message FROM deployments d WHERE d.app_id=a.id AND d.status='success' ORDER BY d.id DESC LIMIT 1) AS running_message`

func (s *Server) apps(w http.ResponseWriter, r *http.Request) {
	rows, e := s.DB.Query(`SELECT ` + appListColumns + ` FROM apps a LEFT JOIN repositories r ON r.id=a.repo_id ORDER BY a.id DESC`)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) appGet(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	if id == 0 {
		writeError(w, 400, "invalid app ID")
		return
	}
	rows, e := s.DB.Query(`SELECT `+appListColumns+` FROM apps a LEFT JOIN repositories r ON r.id=a.repo_id WHERE a.id=?`, id)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "app not found")
		return
	}
	spec, err := deploy.LoadSpec(s.DB, s.Key, id)
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	app := rows[0]
	// The dashboard is single-administrator; values are returned so they can be edited.
	app["env"] = spec.Env
	app["build_args"] = spec.BuildArgs
	deps, _ := s.DB.Query(`SELECT d.id,d.status,d.stage,d.branch,d.commit_sha,d.commit_message,d.commit_author,d.image_tag,d.previous_image,d.trigger_source,d.requested_by,d.scheduled_at,d.created_at,d.started_at,d.finished_at FROM deployments d WHERE d.app_id=? ORDER BY d.id DESC LIMIT 50`, id)
	out := map[string]any{"app": app, "deployments": deps, "deploy_hook": s.appDeployHookPath(id), "webhook": nil}
	if repoID := iv(app["repo_id"]); repoID > 0 {
		repo, _ := s.DB.Query(`SELECT id,provider,auth_type,full_name,clone_url,CASE WHEN webhook_secret_enc!='' THEN 1 ELSE 0 END AS has_secret FROM repositories WHERE id=?`, repoID)
		if len(repo) > 0 {
			hook := map[string]any{"provider": repo[0]["provider"], "auth_type": repo[0]["auth_type"], "full_name": repo[0]["full_name"], "clone_url": repo[0]["clone_url"], "has_secret": repo[0]["has_secret"]}
			if str(repo[0]["auth_type"]) == "github_app" {
				hook["mode"] = "github_app"
			} else {
				hook["mode"] = "repository"
				hook["path"] = fmt.Sprintf("/webhooks/%s/%d", str(repo[0]["provider"]), repoID)
			}
			out["webhook"] = hook
		}
		out["deliveries"], _ = s.DB.Query(`SELECT id,provider,event,branch,commit_sha,outcome,detail,created_at FROM webhook_deliveries WHERE repo_id=? OR app_id=? ORDER BY id DESC LIMIT 25`, repoID, id)
	} else {
		out["deliveries"], _ = s.DB.Query(`SELECT id,provider,event,branch,commit_sha,outcome,detail,created_at FROM webhook_deliveries WHERE app_id=? ORDER BY id DESC LIMIT 25`, id)
	}
	writeJSON(w, 200, out)
}

// appInput is the body of POST /api/apps and PUT /api/apps/{id}.
type appInput struct {
	Name            string            `json:"name"`
	SourceType      string            `json:"source_type"`
	Image           string            `json:"image"`
	RepoID          int64             `json:"repo_id"`
	Branch          string            `json:"branch"`
	Dockerfile      string            `json:"dockerfile"`
	BuildContext    string            `json:"build_context"`
	BuildArgs       map[string]string `json:"build_args"`
	ContainerPort   int               `json:"container_port"`
	HostPort        int               `json:"host_port"`
	PublishAddress  string            `json:"publish_address"`
	Ports           []string          `json:"ports"`
	NetworkMode     string            `json:"network_mode"`
	NetworkName     string            `json:"network_name"`
	Volumes         []string          `json:"volumes"`
	RestartPolicy   string            `json:"restart_policy"`
	MemoryLimit     string            `json:"memory_limit"`
	CPULimit        string            `json:"cpu_limit"`
	Command         string            `json:"command"`
	HealthPath      string            `json:"health_path"`
	Domain          string            `json:"domain"`
	AutoDeploy      bool              `json:"auto_deploy"`
	RequireApproval bool              `json:"require_approval"`
	Env             map[string]string `json:"env"`
	BuildType       string            `json:"build_type"`
	WatchPaths      []string          `json:"watch_paths"`
	KeepImages      int               `json:"keep_images"`
}

// appRecord validates input and returns the column values to store.
// selfID is the app being edited (0 when creating), for uniqueness checks.
func (s *Server) appRecord(in appInput, selfID int64) (deploy.AppSpec, map[string]any, int, error) {
	spec := deploy.AppSpec{
		Name: strings.TrimSpace(in.Name), SourceType: in.SourceType, Image: in.Image, RepoID: in.RepoID, Branch: strings.TrimSpace(in.Branch),
		Dockerfile: strings.TrimSpace(in.Dockerfile), BuildContext: strings.TrimSpace(in.BuildContext), BuildArgs: in.BuildArgs,
		ContainerPort: in.ContainerPort, HostPort: in.HostPort, PublishAddress: in.PublishAddress, ExtraPorts: in.Ports,
		NetworkMode: in.NetworkMode, NetworkName: strings.TrimSpace(in.NetworkName), Volumes: in.Volumes, RestartPolicy: in.RestartPolicy,
		MemoryLimit: in.MemoryLimit, CPULimit: in.CPULimit, Command: in.Command, HealthPath: strings.TrimSpace(in.HealthPath),
		Domain: strings.TrimSpace(in.Domain), Env: in.Env, BuildType: in.BuildType, WatchPaths: in.WatchPaths, KeepImages: in.KeepImages,
	}
	if spec.WatchPaths == nil {
		spec.WatchPaths = []string{}
	}
	if spec.Env == nil {
		spec.Env = map[string]string{}
	}
	if spec.BuildArgs == nil {
		spec.BuildArgs = map[string]string{}
	}
	if spec.ExtraPorts == nil {
		spec.ExtraPorts = []string{}
	}
	if spec.Volumes == nil {
		spec.Volumes = []string{}
	}
	if slugify(spec.Name) == "" || len(spec.Name) > 80 {
		return spec, nil, 400, fmt.Errorf("app name is required and must be under 80 characters")
	}
	if err := spec.Normalize(); err != nil {
		return spec, nil, 400, err
	}
	if !edge.ValidDomain(spec.Domain) {
		return spec, nil, 400, fmt.Errorf("invalid domain")
	}
	if spec.Domain != "" {
		used, err := s.DB.Query(`SELECT id FROM apps WHERE domain=? AND id!=?`, spec.Domain, selfID)
		if err != nil {
			return spec, nil, 500, err
		}
		if len(used) > 0 {
			return spec, nil, 409, fmt.Errorf("this hostname is already assigned to another application")
		}
	}
	used, err := s.DB.Query(`SELECT name FROM apps WHERE host_port=? AND id!=?`, spec.HostPort, selfID)
	if err != nil {
		return spec, nil, 500, err
	}
	if len(used) > 0 {
		return spec, nil, 409, fmt.Errorf("host port %d is already used by %s", spec.HostPort, str(used[0]["name"]))
	}
	var repoID any
	if spec.SourceType == deploy.SourceGit {
		repo, e := s.DB.Query(`SELECT id FROM repositories WHERE id=?`, spec.RepoID)
		if e != nil || len(repo) == 0 {
			return spec, nil, 400, fmt.Errorf("repository does not exist")
		}
		repoID = spec.RepoID
	}
	envText, err := deploy.FormatEnvFile(spec.Env)
	if err != nil {
		return spec, nil, 400, fmt.Errorf("environment: %w", err)
	}
	envEnc, err := security.Encrypt(s.Key, envText)
	if err != nil {
		return spec, nil, 500, err
	}
	argsText, err := deploy.FormatEnvFile(spec.BuildArgs)
	if err != nil {
		return spec, nil, 400, fmt.Errorf("build arguments: %w", err)
	}
	argsEnc, err := security.Encrypt(s.Key, argsText)
	if err != nil {
		return spec, nil, 500, err
	}
	return spec, map[string]any{
		"name": spec.Name, "source_type": spec.SourceType, "image": spec.Image, "repo_id": repoID, "branch": spec.Branch,
		"dockerfile": spec.Dockerfile, "build_context": spec.BuildContext, "build_args_enc": argsEnc,
		"container_port": spec.ContainerPort, "host_port": spec.HostPort, "publish_address": spec.PublishAddress,
		"extra_ports": strings.Join(spec.ExtraPorts, "\n"), "network_mode": spec.NetworkMode, "network_name": spec.NetworkName,
		"volumes": strings.Join(spec.Volumes, "\n"), "restart_policy": spec.RestartPolicy, "memory_limit": spec.MemoryLimit,
		"cpu_limit": spec.CPULimit, "command": spec.Command, "health_path": spec.HealthPath, "domain": spec.Domain,
		"auto_deploy": boolInt(in.AutoDeploy), "require_approval": boolInt(in.RequireApproval), "env_enc": envEnc,
		"build_type": spec.BuildType, "watch_paths": strings.Join(spec.WatchPaths, "\n"), "keep_images": spec.KeepImages,
	}, 0, nil
}

// appFieldOrder fixes the column order for INSERT and UPDATE statements.
var appFieldOrder = []string{"name", "source_type", "image", "repo_id", "branch", "dockerfile", "build_context", "build_args_enc", "container_port", "host_port", "publish_address", "extra_ports", "network_mode", "network_name", "volumes", "restart_policy", "memory_limit", "cpu_limit", "command", "health_path", "domain", "auto_deploy", "require_approval", "env_enc", "build_type", "watch_paths", "keep_images"}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (s *Server) appCreate(w http.ResponseWriter, r *http.Request) {
	var in appInput
	if !decodeJSON(w, r, &in) {
		return
	}
	spec, rec, code, err := s.appRecord(in, 0)
	if err != nil {
		writeError(w, code, err.Error())
		return
	}
	slug := slugify(spec.Name)
	cols := append([]string{"slug", "status", "created_at", "updated_at"}, appFieldOrder...)
	args := []any{slug, "created", now(), now()}
	for _, c := range appFieldOrder {
		args = append(args, rec[c])
	}
	res, err := s.DB.Exec(`INSERT INTO apps(`+strings.Join(cols, ",")+`) VALUES(?`+strings.Repeat(",?", len(cols)-1)+`)`, args...)
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeError(w, 409, "an application with this name already exists")
			return
		}
		writeError(w, 409, err.Error())
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "app.create", fmt.Sprint(res), "application configured ("+spec.SourceType+")")
	if spec.Domain != "" {
		s.syncEdge(r.Context())
	}
	writeJSON(w, 201, map[string]any{"id": res, "slug": slug})
}

// appUpdate saves new settings. They take effect on the next deploy, or right
// away through POST /api/apps/{id}/apply.
func (s *Server) appUpdate(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	if id == 0 {
		writeError(w, 400, "invalid app ID")
		return
	}
	existing, err := s.DB.Query(`SELECT slug,domain,host_port FROM apps WHERE id=?`, id)
	if err != nil || len(existing) == 0 {
		writeError(w, 404, "app not found")
		return
	}
	var in appInput
	if !decodeJSON(w, r, &in) {
		return
	}
	spec, rec, code, err := s.appRecord(in, id)
	if err != nil {
		writeError(w, code, err.Error())
		return
	}
	sets := make([]string, 0, len(appFieldOrder)+1)
	args := make([]any, 0, len(appFieldOrder)+2)
	for _, c := range appFieldOrder {
		sets = append(sets, c+"=?")
		args = append(args, rec[c])
	}
	sets = append(sets, "updated_at=?")
	args = append(args, now(), id)
	if _, err := s.DB.Exec(`UPDATE apps SET `+strings.Join(sets, ",")+` WHERE id=?`, args...); err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			writeError(w, 409, "another application already uses this name")
			return
		}
		writeError(w, 409, err.Error())
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "app.update", fmt.Sprint(id), "settings changed")
	if spec.Domain != str(existing[0]["domain"]) || (spec.Domain != "" && int64(spec.HostPort) != iv(existing[0]["host_port"])) {
		s.syncEdge(r.Context())
	}
	writeJSON(w, 200, map[string]any{"ok": true, "id": id, "slug": str(existing[0]["slug"])})
}

// appApply restarts the app on its current image with its saved settings
// (environment, ports, network, volumes, limits) without rebuilding.
func (s *Server) appApply(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	if id == 0 {
		writeError(w, 400, "invalid app ID")
		return
	}
	if err := s.Worker.ApplyImage(r.Context(), id, ""); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	_, _ = s.DB.Exec(`UPDATE apps SET status='running',updated_at=? WHERE id=?`, now(), id)
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "app.apply", fmt.Sprint(id), "settings applied without rebuild")
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) appDeploy(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	if id == 0 {
		writeError(w, 400, "invalid app ID")
		return
	}
	var in struct {
		Source string `json:"source"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&in)
	if in.Source == "" || len(in.Source) > 40 {
		in.Source = "manual"
	}
	sess, _ := s.session(r)
	depID, status, e := s.startDeployment(id, deployMeta{Source: in.Source, Actor: sess.Username})
	if e != nil {
		writeError(w, 400, e.Error())
		return
	}
	s.auditEvent(sess.Username, "deployment.request", fmt.Sprint(depID), in.Source)
	writeJSON(w, 202, map[string]any{"id": depID, "status": status})
}
func (s *Server) appSchedule(w http.ResponseWriter, r *http.Request) {
	appID := pathID(r.PathValue("id"))
	if appID == 0 {
		writeError(w, 400, "invalid app ID")
		return
	}
	var in struct {
		RunAt string `json:"run_at"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	runAt, err := time.Parse(time.RFC3339, in.RunAt)
	if err != nil || !runAt.After(time.Now().Add(30*time.Second)) || runAt.After(time.Now().Add(365*24*time.Hour)) {
		writeError(w, 400, "run_at must be an RFC3339 timestamp between 30 seconds and 365 days in the future")
		return
	}
	rows, err := s.DB.Query(`SELECT id FROM apps WHERE id=?`, appID)
	if err != nil || len(rows) == 0 {
		writeError(w, 404, "app not found")
		return
	}
	sess, _ := s.session(r)
	id, err := s.DB.Exec(`INSERT INTO deployments(app_id,status,trigger_source,requested_by,scheduled_at,created_at) VALUES(?,'scheduled','scheduled',?,?,?)`, appID, sess.Username, runAt.UTC().Format(time.RFC3339), now())
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	s.auditEvent(sess.Username, "deployment.schedule", fmt.Sprint(id), runAt.UTC().Format(time.RFC3339))
	writeJSON(w, 202, map[string]any{"id": id, "status": "scheduled", "scheduled_at": runAt.UTC().Format(time.RFC3339)})
}
func (s *Server) appAction(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	rows, e := s.DB.Query(`SELECT slug FROM apps WHERE id=?`, id)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "app not found")
		return
	}
	var in struct {
		Action string `json:"action"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	slug := str(rows[0]["slug"])
	unit := "podploy-app-" + slug + ".service"
	var cmd *exec.Cmd
	switch in.Action {
	case "restart", "start", "stop":
		cmd = exec.CommandContext(r.Context(), s.Cfg.SystemctlBinary, "--user", in.Action, unit)
	default:
		writeError(w, 400, "action must be start, stop or restart")
		return
	}
	out, e := cmd.CombinedOutput()
	if e != nil {
		writeError(w, 502, e.Error()+" "+string(out))
		return
	}
	_, _ = s.DB.Exec(`UPDATE apps SET status=?,updated_at=? WHERE id=?`, map[bool]string{true: "stopped", false: "running"}[in.Action == "stop"], now(), id)
	writeJSON(w, 200, map[string]any{"ok": true, "output": string(out)})
}
func (s *Server) appRollback(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	if id == 0 {
		writeError(w, 400, "invalid app ID")
		return
	}
	var in struct {
		DeploymentID int64 `json:"deployment_id"`
	}
	_ = decodeJSON(w, r, &in)
	rows, e := s.DB.Query(`SELECT current_image FROM apps WHERE id=?`, id)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "app not found")
		return
	}
	var target string
	var src map[string]any
	if in.DeploymentID > 0 {
		rr, _ := s.DB.Query(`SELECT image_tag,commit_sha,commit_message,commit_author,branch FROM deployments WHERE id=? AND app_id=? AND status='success'`, in.DeploymentID, id)
		if len(rr) > 0 {
			target, src = str(rr[0]["image_tag"]), rr[0]
		}
	} else {
		rr, _ := s.DB.Query(`SELECT image_tag,commit_sha,commit_message,commit_author,branch FROM deployments WHERE app_id=? AND status='success' AND image_tag!=? ORDER BY id DESC LIMIT 1`, id, str(rows[0]["current_image"]))
		if len(rr) > 0 {
			target, src = str(rr[0]["image_tag"]), rr[0]
		}
	}
	if target == "" {
		writeError(w, 409, "no previous successful deployment available")
		return
	}
	if target == str(rows[0]["current_image"]) {
		writeError(w, 409, "that release is already running")
		return
	}
	if out, err := s.Podman.Must(r.Context(), "image", "exists", target); err != nil {
		writeError(w, 409, "the image for that release was removed from this host ("+strings.TrimSpace(out)+"); redeploy its commit instead")
		return
	}
	if e = s.Worker.ApplyImage(r.Context(), id, target); e != nil {
		writeError(w, 502, e.Error())
		return
	}
	old := str(rows[0]["current_image"])
	_, _ = s.DB.Exec(`UPDATE apps SET current_image=?,status='running',updated_at=? WHERE id=?`, target, now(), id)
	sess, _ := s.session(r)
	depID, _ := s.DB.Exec(`INSERT INTO deployments(app_id,status,stage,image_tag,previous_image,trigger_source,requested_by,branch,commit_sha,commit_message,commit_author,created_at,started_at,finished_at,log_text) VALUES(?,'success','done',?,?,'rollback',?,?,?,?,?,?,?,?,?)`, id, target, old, sess.Username, str(src["branch"]), str(src["commit_sha"]), str(src["commit_message"]), str(src["commit_author"]), now(), now(), now(), "==> Rolled back from "+old+" to "+target+"\n")
	s.auditEvent(sess.Username, "app.rollback", fmt.Sprint(id), "rolled back to "+target)
	s.publishEvent("deployment.status", map[string]any{"deployment_id": depID, "status": "success", "app_id": id})
	writeJSON(w, 200, map[string]any{"ok": true, "image": target})
}
func (s *Server) appDelete(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	rows, err := s.DB.Query(`SELECT slug,name FROM apps WHERE id=?`, id)
	if err != nil || len(rows) == 0 {
		writeError(w, 404, "app not found")
		return
	}
	slug := str(rows[0]["slug"])
	unit := "podploy-app-" + slug + ".service"
	// Stop first, then remove its Quadlet definition. The application volume is never deleted.
	_, _ = exec.CommandContext(r.Context(), s.Cfg.SystemctlBinary, "--user", "stop", unit).CombinedOutput()
	home, _ := os.UserHomeDir()
	quadlet := filepath.Join(home, ".config", "containers", "systemd", "podploy-app-"+slug+".container")
	_ = os.Remove(quadlet)
	if out, e := exec.CommandContext(r.Context(), s.Cfg.SystemctlBinary, "--user", "daemon-reload").CombinedOutput(); e != nil {
		writeError(w, 502, e.Error()+" "+string(out))
		return
	}
	if _, err = s.DB.Exec(`DELETE FROM apps WHERE id=?`, id); err != nil {
		writeError(w, 409, err.Error())
		return
	}
	// Remove the generated plaintext environment file after the service is stopped.
	// Named Podman volumes are intentionally retained for possible later recovery.
	appDataDir := filepath.Join(s.Cfg.DataDir, "apps", slug)
	_ = os.Remove(filepath.Join(appDataDir, "app.env"))
	_ = os.Remove(appDataDir)
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "app.delete", fmt.Sprint(id), "application removed; data volumes retained")
	s.syncEdge(r.Context())
	writeJSON(w, 200, map[string]any{"ok": true, "volumes_retained": true})
}

func (s *Server) approveDeployment(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	rows, e := s.DB.Query(`SELECT status FROM deployments WHERE id=?`, id)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "deployment not found")
		return
	}
	if str(rows[0]["status"]) != "waiting_approval" {
		writeError(w, 409, "deployment is not waiting for approval")
		return
	}
	_, e = s.DB.Exec(`UPDATE deployments SET status='queued' WHERE id=?`, id)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	if e = s.Worker.Enqueue(id); e != nil {
		writeError(w, 503, e.Error())
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "deployment.approve", fmt.Sprint(id), "deployment approved")
	writeJSON(w, 202, map[string]any{"ok": true, "status": "queued"})
}

func (s *Server) edgeStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, s.Edge.Status(r.Context()))
}
func (s *Server) edgeApply(w http.ResponseWriter, r *http.Request) {
	var in struct {
		AdminDomain string `json:"admin_domain"`
		TunnelToken string `json:"tunnel_token"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if strings.ContainsAny(in.TunnelToken, "\x00\r\n") || len(in.TunnelToken) > 4096 {
		writeError(w, 400, "invalid Cloudflare tunnel token")
		return
	}
	if in.TunnelToken == "" {
		if v, e := s.getSetting("cloudflare_tunnel_token"); e == nil {
			in.TunnelToken = v
		}
	} else if err := s.setSetting("cloudflare_tunnel_token", in.TunnelToken); err != nil {
		writeError(w, 500, "could not store Cloudflare token")
		return
	}
	if in.AdminDomain != "" {
		if err := s.setSetting("admin_domain", in.AdminDomain); err != nil {
			writeError(w, 500, "could not store dashboard hostname")
			return
		}
	} else {
		in.AdminDomain, _ = s.getSetting("admin_domain")
	}
	rows, e := s.DB.Query(`SELECT domain,host_port,name FROM apps WHERE domain!='' ORDER BY id`)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	routes := make([]edge.Route, 0)
	for _, r := range rows {
		routes = append(routes, edge.Route{Domain: str(r["domain"]), Port: int(iv(r["host_port"])), Name: str(r["name"])})
	}
	if e = s.Edge.Apply(r.Context(), in.AdminDomain, in.TunnelToken, routes); e != nil {
		writeError(w, 502, e.Error())
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "edge.apply", "caddy/cloudflare", "edge configuration applied")
	writeJSON(w, 200, map[string]any{"ok": true, "status": s.Edge.Status(r.Context()), "cloudflare_origin": "http://localhost:8080", "note": "Configure the Cloudflare Tunnel public-hostname route to http://localhost:8080 in Cloudflare Zero Trust if the tunnel is remotely managed."})
}
func (s *Server) edgeRestart(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Service string `json:"service"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	unit := in.Service + ".service"
	if in.Service != "podploy-caddy" && in.Service != "podploy-cloudflared" {
		writeError(w, 400, "unsupported edge service")
		return
	}
	if e := s.Edge.Restart(r.Context(), unit); e != nil {
		writeError(w, 502, e.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}

func (s *Server) settingsGet(w http.ResponseWriter, r *http.Request) {
	admin, _ := s.getSetting("admin_domain")
	tunnel, _ := s.getSetting("cloudflare_tunnel_token")
	bot, _ := s.getSetting("telegram_bot_token")
	chat, _ := s.getSetting("telegram_chat_id")
	smtpHost, _ := s.getSetting("smtp_host")
	smtpTo, _ := s.getSetting("smtp_to")
	smtpPass, _ := s.getSetting("smtp_password")
	hook, _ := s.getSetting("notify_webhook_url")
	writeJSON(w, 200, map[string]any{"admin_domain": admin, "cloudflare_tunnel_configured": tunnel != "", "telegram_configured": bot != "" && chat != "", "telegram_chat_id": chat, "email_configured": smtpHost != "" && smtpTo != "" && smtpPass != "", "smtp_host": smtpHost, "smtp_to": smtpTo, "chat_webhook_configured": hook != "", "listen_addr": s.Cfg.ListenAddr, "data_dir": s.Cfg.DataDir, "podman_rootless": true, "single_node": true})
}
func (s *Server) telegramSave(w http.ResponseWriter, r *http.Request) {
	var in struct {
		BotToken string `json:"bot_token"`
		ChatID   string `json:"chat_id"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.BotToken != "" {
		if e := s.setSetting("telegram_bot_token", in.BotToken); e != nil {
			writeError(w, 500, e.Error())
			return
		}
	}
	if in.ChatID != "" {
		if e := s.setSetting("telegram_chat_id", in.ChatID); e != nil {
			writeError(w, 500, e.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) telegramTest(w http.ResponseWriter, r *http.Request) {
	t, e := s.telegram()
	if e != nil {
		writeError(w, 400, e.Error())
		return
	}
	if e = t.Send(r.Context(), "Podploy notification test: integration is working."); e != nil {
		writeError(w, 502, e.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) telegram() (notify.Telegram, error) {
	token, e := s.getSetting("telegram_bot_token")
	if e != nil {
		return notify.Telegram{}, e
	}
	chat, e := s.getSetting("telegram_chat_id")
	if e != nil {
		return notify.Telegram{}, e
	}
	if token == "" || chat == "" {
		return notify.Telegram{}, fmt.Errorf("configure Telegram bot token and chat ID first")
	}
	return notify.Telegram{Token: token, ChatID: chat}, nil
}
func (s *Server) getSetting(key string) (string, error) {
	rows, e := s.DB.Query(`SELECT value_enc FROM settings WHERE key=?`, key)
	if e != nil || len(rows) == 0 {
		return "", e
	}
	return security.Decrypt(s.Key, str(rows[0]["value_enc"]))
}
func (s *Server) setSetting(key, value string) error {
	enc, e := security.Encrypt(s.Key, value)
	if e != nil {
		return e
	}
	_, e = s.DB.Exec(`INSERT INTO settings(key,value_enc,updated_at) VALUES(?,?,?) ON CONFLICT(key) DO UPDATE SET value_enc=excluded.value_enc,updated_at=excluded.updated_at`, key, enc, now())
	return e
}

func (s *Server) registries(w http.ResponseWriter, r *http.Request) {
	rows, e := s.DB.Query(`SELECT id,registry,username,created_at FROM registries ORDER BY id DESC`)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) registryLogin(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Registry string `json:"registry"`
		Username string `json:"username"`
		Password string `json:"password"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if !validRegistry(in.Registry) || in.Username == "" || in.Password == "" {
		writeError(w, 400, "valid registry, username and password are required")
		return
	}
	authfile := filepath.Join(s.Cfg.DataDir, "containers-auth.json")
	out, e := s.Podman.RunWithEnvInput(r.Context(), 30*time.Second, in.Password, []string{"REGISTRY_AUTH_FILE=" + authfile}, "login", "--authfile", authfile, "--username", in.Username, "--password-stdin", in.Registry)
	_ = out
	if e != nil {
		writeError(w, 502, e.Error())
		return
	}
	_ = os.Chmod(authfile, 0600)
	enc, _ := security.Encrypt(s.Key, in.Username)
	_, e = s.DB.Exec(`INSERT INTO registries(registry,username,auth_enc,created_at) VALUES(?,?,?,?) ON CONFLICT(registry) DO UPDATE SET username=excluded.username,auth_enc=excluded.auth_enc,created_at=excluded.created_at`, in.Registry, in.Username, enc, now())
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "registry": in.Registry})
}
func (s *Server) registryLogout(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Registry string `json:"registry"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	authfile := filepath.Join(s.Cfg.DataDir, "containers-auth.json")
	_, e := s.Podman.RunWithEnv(r.Context(), 20*time.Second, []string{"REGISTRY_AUTH_FILE=" + authfile}, "logout", "--authfile", authfile, in.Registry)
	if e != nil {
		writeError(w, 502, e.Error())
		return
	}
	_, _ = s.DB.Exec(`DELETE FROM registries WHERE registry=?`, in.Registry)
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) databaseBackup(w http.ResponseWriter, r *http.Request) {
	dir := filepath.Join(s.Cfg.DataDir, "backups")
	if err := os.MkdirAll(dir, 0700); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	path := filepath.Join(dir, "podploy-db-"+time.Now().UTC().Format("20060102T150405Z")+".sqlite")
	if err := s.DB.BackupTo(path); err != nil {
		writeError(w, 500, err.Error())
		return
	}
	_ = os.Chmod(path, 0600)
	st, _ := os.Stat(path)
	size := int64(0)
	if st != nil {
		size = st.Size()
	}
	id, err := s.DB.Exec(`INSERT INTO backups(kind,resource_name,file_path,size_bytes,status,created_at) VALUES('database','podploy',?,?,'success',?)`, path, size, now())
	if err != nil {
		writeError(w, 500, err.Error())
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "backup.database", fmt.Sprint(id), "SQLite online backup created")
	writeJSON(w, 201, map[string]any{"ok": true, "id": id, "size_bytes": size})
}

func (s *Server) backups(w http.ResponseWriter, r *http.Request) {
	rows, e := s.DB.Query(`SELECT id,kind,resource_name,size_bytes,status,created_at FROM backups ORDER BY id DESC`)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}
func (s *Server) backupDownload(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	rows, e := s.DB.Query(`SELECT file_path,resource_name FROM backups WHERE id=? AND status='success'`, id)
	if e != nil || len(rows) == 0 {
		writeError(w, 404, "backup not found")
		return
	}
	path := str(rows[0]["file_path"])
	base := filepath.Base(path)
	if strings.Contains(base, "..") || !strings.HasPrefix(filepath.Clean(path), filepath.Join(s.Cfg.DataDir, "backups")) {
		writeError(w, 400, "invalid backup path")
		return
	}
	w.Header().Set("Content-Disposition", "attachment; filename=\""+base+"\"")
	http.ServeFile(w, r, path)
}
func (s *Server) backupRestore(w http.ResponseWriter, r *http.Request) {
	id := pathID(r.PathValue("id"))
	rows, err := s.DB.Query(`SELECT kind,resource_name,file_path FROM backups WHERE id=? AND status='success'`, id)
	if err != nil || len(rows) == 0 {
		writeError(w, 404, "backup not found")
		return
	}
	if str(rows[0]["kind"]) != "volume" {
		writeError(w, 409, "only volume backups can be restored through Podman; database backups are downloaded and restored using the documented maintenance procedure")
		return
	}
	volume, path := str(rows[0]["resource_name"]), str(rows[0]["file_path"])
	if !validResourceName(volume) || !strings.HasPrefix(filepath.Clean(path), filepath.Join(s.Cfg.DataDir, "backups")) {
		writeError(w, 400, "invalid backup metadata")
		return
	}
	if _, err = os.Stat(path); err != nil {
		writeError(w, 404, "backup archive is missing")
		return
	}
	out, err := s.Podman.Must(r.Context(), "volume", "import", volume, path)
	if err != nil {
		writeError(w, 502, err.Error()+" "+out)
		return
	}
	sess, _ := s.session(r)
	s.auditEvent(sess.Username, "backup.restore", volume, "volume backup imported; existing files may be overwritten")
	writeJSON(w, 200, map[string]any{"ok": true, "volume": volume, "warning": "Podman merges archive contents into the existing volume; take a fresh backup first if its current state matters."})
}

func (s *Server) audit(w http.ResponseWriter, r *http.Request) {
	rows, e := s.DB.Query(`SELECT id,actor,action,target,details,created_at FROM audit_events ORDER BY id DESC LIMIT 250`)
	if e != nil {
		writeError(w, 500, e.Error())
		return
	}
	writeJSON(w, 200, rows)
}

func validResourceName(v string) bool {
	return regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`).MatchString(v)
}
func safeID(v string) string {
	if !regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`).MatchString(v) {
		return ""
	}
	return v
}
func validImageRef(v string) bool {
	return v != "" && len(v) < 256 && !strings.ContainsAny(v, " \n\r\x00") && !strings.HasPrefix(v, "-")
}
func pathID(v string) int64 {
	n, _ := strconv.ParseInt(v, 10, 64)
	if n < 1 {
		return 0
	}
	return n
}
func slugify(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := false
	for _, r := range s {
		ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9')
		if ok {
			b.WriteRune(r)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.Trim(b.String(), "-")
}
func branchNameOK(v string) bool {
	return v != "" && !strings.HasPrefix(v, "-") && !strings.Contains(v, "..") && regexp.MustCompile(`^[A-Za-z0-9._/-]+$`).MatchString(v)
}
func validHTTPRepo(v string) bool {
	u, e := url.Parse(v)
	return e == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil && u.Fragment == "" && u.RawQuery == ""
}
func basic(u, p string) string { return base64Std(u + ":" + p) }

// gitCommandEnv carries Git credentials in an HTTP header, never the URL.
func gitCommandEnv(u, token string) []string {
	env := append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
	if token != "" {
		env = append(env, "GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=http.extraheader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+basic(u, token), "GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false")
	}
	return env
}
func base64Std(v string) string { return base64.StdEncoding.EncodeToString([]byte(v)) }
func validRegistry(v string) bool {
	return v != "" && len(v) < 256 && !strings.ContainsAny(v, " /\n\r\x00") && !strings.Contains(v, "://")
}

func (s *Server) emailSave(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Host     string `json:"host"`
		Port     int    `json:"port"`
		Username string `json:"username"`
		Password string `json:"password"`
		From     string `json:"from"`
		To       string `json:"to"`
	}
	if !decodeJSON(w, r, &in) {
		return
	}
	if in.Host == "" || in.Port < 1 || in.Port > 65535 || in.From == "" || in.To == "" {
		writeError(w, 400, "SMTP host, port, sender and recipient are required")
		return
	}
	values := map[string]string{"smtp_host": in.Host, "smtp_port": strconv.Itoa(in.Port), "smtp_username": in.Username, "smtp_from": in.From, "smtp_to": in.To}
	if in.Password != "" {
		values["smtp_password"] = in.Password
	}
	for k, v := range values {
		if err := s.setSetting(k, v); err != nil {
			writeError(w, 500, err.Error())
			return
		}
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) emailTest(w http.ResponseWriter, r *http.Request) {
	e, err := s.email()
	if err != nil {
		writeError(w, 400, err.Error())
		return
	}
	if err = e.Send("Podploy SMTP test", "Podploy email notifications are configured and working."); err != nil {
		writeError(w, 502, err.Error())
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true})
}
func (s *Server) email() (notify.Email, error) {
	host, _ := s.getSetting("smtp_host")
	portS, _ := s.getSetting("smtp_port")
	user, _ := s.getSetting("smtp_username")
	pass, _ := s.getSetting("smtp_password")
	from, _ := s.getSetting("smtp_from")
	to, _ := s.getSetting("smtp_to")
	port, err := strconv.Atoi(portS)
	if err != nil {
		return notify.Email{}, fmt.Errorf("SMTP port is not configured")
	}
	if host == "" || from == "" || to == "" {
		return notify.Email{}, fmt.Errorf("SMTP settings are incomplete")
	}
	return notify.Email{Host: host, Port: port, Username: user, Password: pass, From: from, To: to}, nil
}
