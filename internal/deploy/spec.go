package deploy

import (
	"fmt"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/syenalabs/podploy/internal/security"
	"github.com/syenalabs/podploy/internal/store"
)

// Source types: an app is either built from a Git repository with a
// Dockerfile, or runs a prebuilt image pulled from a registry.
const (
	SourceGit   = "git"
	SourceImage = "image"
)

// Network modes. "bridge" uses Podman's default network, "custom" joins a
// named Podman network (so apps can reach each other by container name), and
// "host" shares the host network namespace.
const (
	NetworkBridge = "bridge"
	NetworkCustom = "custom"
	NetworkHost   = "host"
)

// AppSpec is everything needed to build and run one application.
type AppSpec struct {
	ID             int64
	Name           string
	Slug           string
	SourceType     string
	RepoID         int64
	Branch         string
	Dockerfile     string
	BuildContext   string
	BuildArgs      map[string]string
	Image          string
	ContainerPort  int
	HostPort       int
	PublishAddress string
	ExtraPorts     []string
	NetworkMode    string
	NetworkName    string
	Volumes        []string
	RestartPolicy  string
	MemoryLimit    string
	CPULimit       string
	Command        string
	HealthPath     string
	Domain         string
	Env            map[string]string
	CurrentImage   string
	// BuildType is "dockerfile" (default) or "static" (serve the build
	// context folder with Caddy, no Dockerfile needed).
	BuildType string
	// WatchPaths limits push-triggered deploys to pushes that change files
	// under one of these repository paths (empty means every push).
	WatchPaths []string
	// KeepImages is how many release images to keep for rollback.
	KeepImages int
}

// Build types for Git applications.
const (
	BuildDockerfile = "dockerfile"
	BuildStatic     = "static"
)

// AppColumns is the column list LoadSpec reads; kept in one place so the
// worker, rollback and settings API agree on what an app is.
const AppColumns = `id,name,slug,source_type,repo_id,branch,dockerfile,build_context,build_args_enc,image,container_port,host_port,publish_address,extra_ports,network_mode,network_name,volumes,restart_policy,memory_limit,cpu_limit,command,health_path,domain,env_enc,current_image,build_type,watch_paths,keep_images`

// LoadSpec reads an app and decrypts its environment and build arguments.
func LoadSpec(db *store.DB, key []byte, id int64) (AppSpec, error) {
	rows, err := db.Query(`SELECT `+AppColumns+` FROM apps WHERE id=?`, id)
	if err != nil {
		return AppSpec{}, err
	}
	if len(rows) == 0 {
		return AppSpec{}, fmt.Errorf("app not found")
	}
	r := rows[0]
	s := AppSpec{
		ID: intVal(r["id"]), Name: strVal(r["name"]), Slug: strVal(r["slug"]), SourceType: strVal(r["source_type"]),
		RepoID: intVal(r["repo_id"]), Branch: strVal(r["branch"]), Dockerfile: strVal(r["dockerfile"]), BuildContext: strVal(r["build_context"]),
		Image: strVal(r["image"]), ContainerPort: int(intVal(r["container_port"])), HostPort: int(intVal(r["host_port"])),
		PublishAddress: strVal(r["publish_address"]), ExtraPorts: SplitLines(strVal(r["extra_ports"])), NetworkMode: strVal(r["network_mode"]),
		NetworkName: strVal(r["network_name"]), Volumes: SplitLines(strVal(r["volumes"])), RestartPolicy: strVal(r["restart_policy"]),
		MemoryLimit: strVal(r["memory_limit"]), CPULimit: strVal(r["cpu_limit"]), Command: strVal(r["command"]),
		HealthPath: strVal(r["health_path"]), Domain: strVal(r["domain"]), CurrentImage: strVal(r["current_image"]),
		BuildType: strVal(r["build_type"]), WatchPaths: SplitLines(strVal(r["watch_paths"])), KeepImages: int(intVal(r["keep_images"])),
	}
	if s.SourceType == "" {
		s.SourceType = SourceGit
	}
	envText, err := security.Decrypt(key, strVal(r["env_enc"]))
	if err != nil {
		return s, fmt.Errorf("decrypt environment: %w", err)
	}
	s.Env = ParseEnvFile(envText)
	argsText, err := security.Decrypt(key, strVal(r["build_args_enc"]))
	if err != nil {
		return s, fmt.Errorf("decrypt build arguments: %w", err)
	}
	s.BuildArgs = ParseEnvFile(argsText)
	return s, nil
}

var (
	envNameRe     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	volumeNameRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	pathRe        = regexp.MustCompile(`^/[A-Za-z0-9_./@+-]*$`)
	networkNameRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
	memoryRe      = regexp.MustCompile(`^[1-9][0-9]{0,6}[bkmgBKMG]?$`)
	cpuRe         = regexp.MustCompile(`^([0-9]{1,3})(\.[0-9]{1,2})?$`)
	imageRe       = regexp.MustCompile(`^[a-z0-9][a-z0-9._/:@-]{0,254}$`)
	portRe        = regexp.MustCompile(`^(?:(\d{1,5}):)?(\d{1,5})(?:/(tcp|udp))?$`)
)

// FormatEnvFile renders KEY="value" lines, sorted for stable output.
func FormatEnvFile(m map[string]string) (string, error) {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	for _, k := range keys {
		v := m[k]
		if !envNameRe.MatchString(k) {
			return "", fmt.Errorf("invalid variable name: %s", k)
		}
		if strings.ContainsAny(v, "\x00\r\n") {
			return "", fmt.Errorf("value of %s must not contain NUL or newline", k)
		}
		fmt.Fprintf(&b, "%s=\"%s\"\n", k, strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(v))
	}
	return b.String(), nil
}

// ParseEnvFile reads what FormatEnvFile writes (and plain KEY=value lines).
func ParseEnvFile(text string) map[string]string {
	out := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		line = strings.TrimRight(line, "\r")
		i := strings.IndexByte(line, '=')
		if i < 1 || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		k, v := strings.TrimSpace(line[:i]), line[i+1:]
		if len(v) >= 2 && v[0] == '"' && v[len(v)-1] == '"' {
			v = strings.NewReplacer("\\\\", "\\", "\\\"", "\"").Replace(v[1 : len(v)-1])
		}
		out[k] = v
	}
	return out
}

// SplitLines returns the trimmed, non-empty lines of s.
func SplitLines(s string) []string {
	out := []string{}
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

// Normalize fills defaults and validates every field. It is used by the API
// before saving and by the worker before writing a Quadlet.
func (s *AppSpec) Normalize() error {
	if s.SourceType == "" {
		s.SourceType = SourceGit
	}
	switch s.SourceType {
	case SourceGit:
		if s.RepoID < 1 {
			return fmt.Errorf("choose a Git repository")
		}
		if !validBranch(s.Branch) {
			return fmt.Errorf("invalid branch name")
		}
		if s.BuildType == "" {
			s.BuildType = BuildDockerfile
		}
		if s.BuildType != BuildDockerfile && s.BuildType != BuildStatic && s.BuildType != BuildAuto {
			return fmt.Errorf("build type must be auto, dockerfile or static")
		}
		if s.Dockerfile == "" {
			s.Dockerfile = "Dockerfile"
		}
		for i, p := range s.WatchPaths {
			p = strings.Trim(strings.TrimSpace(p), "/")
			if p == "" || !insideRepo(p) || strings.ContainsAny(p, "*?[") {
				return fmt.Errorf("watch path %q must be a folder or file inside the repository, such as services/api", s.WatchPaths[i])
			}
			s.WatchPaths[i] = p
		}
		if s.BuildContext == "" {
			s.BuildContext = "."
		}
		for _, p := range []string{s.Dockerfile, s.BuildContext} {
			if !insideRepo(p) {
				return fmt.Errorf("Dockerfile and build context must be relative paths inside the repository")
			}
		}
		for k, v := range s.BuildArgs {
			if !envNameRe.MatchString(k) || strings.ContainsAny(v, "\x00\r\n") {
				return fmt.Errorf("invalid build argument %s", k)
			}
		}
		s.Image = ""
	case SourceImage:
		s.Image = strings.TrimSpace(s.Image)
		if !imageRe.MatchString(s.Image) || strings.Contains(s.Image, "//") {
			return fmt.Errorf("image must be a reference like nginx:1.27 or ghcr.io/org/app:latest")
		}
		s.RepoID, s.Branch, s.Dockerfile, s.BuildContext, s.BuildArgs = 0, "", "", "", map[string]string{}
		s.BuildType, s.WatchPaths = "", []string{}
	default:
		return fmt.Errorf("source must be git or image")
	}
	if s.NetworkMode == "" {
		s.NetworkMode = NetworkBridge
	}
	switch s.NetworkMode {
	case NetworkBridge, NetworkHost:
		s.NetworkName = ""
	case NetworkCustom:
		if !networkNameRe.MatchString(s.NetworkName) || s.NetworkName == "host" || s.NetworkName == "none" {
			return fmt.Errorf("choose a Podman network to attach to")
		}
	default:
		return fmt.Errorf("network mode must be bridge, custom or host")
	}
	if s.ContainerPort < 1 || s.ContainerPort > 65535 || s.HostPort < 1024 || s.HostPort > 65535 {
		return fmt.Errorf("container port must be 1-65535 and host port 1024-65535")
	}
	if s.NetworkMode == NetworkHost && s.HostPort != s.ContainerPort {
		return fmt.Errorf("host networking requires host port and container port to be identical")
	}
	if s.PublishAddress == "" {
		s.PublishAddress = "127.0.0.1"
	}
	if s.PublishAddress != "127.0.0.1" && s.PublishAddress != "0.0.0.0" {
		return fmt.Errorf("publish address must be 127.0.0.1 (local only) or 0.0.0.0 (all interfaces)")
	}
	seen := map[string]bool{fmt.Sprint(s.HostPort): true}
	for i, p := range s.ExtraPorts {
		m := portRe.FindStringSubmatch(strings.TrimSpace(p))
		if m == nil {
			return fmt.Errorf("port %q must look like 8443:443 or 5353:53/udp", p)
		}
		host, ctr := m[1], m[2]
		if host == "" {
			host = ctr
		}
		hp, _ := strconv.Atoi(host)
		cp, _ := strconv.Atoi(ctr)
		if hp < 1024 || hp > 65535 || cp < 1 || cp > 65535 {
			return fmt.Errorf("port %q: host port must be 1024-65535 and container port 1-65535", p)
		}
		proto := m[3]
		if proto == "" {
			proto = "tcp"
		}
		if seen[host+"/"+proto] || (proto == "tcp" && seen[host]) {
			return fmt.Errorf("host port %s is used twice", host)
		}
		seen[host+"/"+proto] = true
		s.ExtraPorts[i] = fmt.Sprintf("%d:%d/%s", hp, cp, proto)
	}
	for i, v := range s.Volumes {
		norm, err := normalizeVolume(v)
		if err != nil {
			return err
		}
		s.Volumes[i] = norm
	}
	if s.KeepImages == 0 {
		s.KeepImages = 5
	}
	if s.KeepImages < 1 || s.KeepImages > 50 {
		return fmt.Errorf("keep images must be between 1 and 50")
	}
	if s.RestartPolicy == "" {
		s.RestartPolicy = "always"
	}
	if s.RestartPolicy != "always" && s.RestartPolicy != "on-failure" && s.RestartPolicy != "no" {
		return fmt.Errorf("restart policy must be always, on-failure or no")
	}
	s.MemoryLimit = strings.ToLower(strings.TrimSpace(s.MemoryLimit))
	if s.MemoryLimit != "" && !memoryRe.MatchString(s.MemoryLimit) {
		return fmt.Errorf("memory limit must look like 512m or 2g")
	}
	s.CPULimit = strings.TrimSpace(s.CPULimit)
	if s.CPULimit != "" {
		if f, err := strconv.ParseFloat(s.CPULimit, 64); !cpuRe.MatchString(s.CPULimit) || err != nil || f <= 0 {
			return fmt.Errorf("CPU limit must be a number of CPUs such as 0.5 or 2")
		}
	}
	s.Command = strings.TrimSpace(s.Command)
	if strings.ContainsAny(s.Command, "\x00\r\n") || len(s.Command) > 1000 {
		return fmt.Errorf("command must be a single line")
	}
	if s.HealthPath != "" && !strings.HasPrefix(s.HealthPath, "/") {
		s.HealthPath = "/" + s.HealthPath
	}
	if strings.ContainsAny(s.HealthPath, " \x00\r\n") {
		return fmt.Errorf("invalid health path")
	}
	for k, v := range s.Env {
		if !envNameRe.MatchString(k) || strings.ContainsAny(v, "\x00\r\n") {
			return fmt.Errorf("invalid environment variable %s", k)
		}
	}
	return nil
}

func insideRepo(p string) bool {
	c := filepath.Clean(p)
	return !filepath.IsAbs(c) && c != ".." && !strings.HasPrefix(c, "../") && !strings.ContainsAny(p, "\x00\r\n")
}

// normalizeVolume accepts "name:/path", "/host/path:/path" and an optional
// ":ro" / ":rw" suffix.
func normalizeVolume(v string) (string, error) {
	parts := strings.Split(strings.TrimSpace(v), ":")
	if len(parts) < 2 || len(parts) > 3 {
		return "", fmt.Errorf("volume %q must look like data:/app/data or /srv/files:/files:ro", v)
	}
	src, dst := parts[0], parts[1]
	mode := ""
	if len(parts) == 3 {
		mode = parts[2]
		if mode != "ro" && mode != "rw" {
			return "", fmt.Errorf("volume %q: option must be ro or rw", v)
		}
	}
	if strings.HasPrefix(src, "/") {
		if !pathRe.MatchString(src) || path.Clean(src) != src || src == "/" {
			return "", fmt.Errorf("volume %q: host path must be a clean absolute path", v)
		}
	} else if !volumeNameRe.MatchString(src) {
		return "", fmt.Errorf("volume %q: name may only use letters, digits, '.', '_' and '-'", v)
	}
	if !pathRe.MatchString(dst) || path.Clean(dst) != dst || dst == "/" {
		return "", fmt.Errorf("volume %q: container path must be a clean absolute path", v)
	}
	out := src + ":" + dst
	if mode == "ro" {
		out += ":ro"
	}
	return out, nil
}

// systemdEscape protects values from systemd specifier and variable expansion.
func systemdEscape(s string) string {
	return strings.NewReplacer("%", "%%", "$", "$$").Replace(s)
}

// Quadlet renders the .container unit that runs image for this app.
func (s AppSpec) Quadlet(image, envFile string) string {
	name := s.Name
	if len(name) > 80 {
		name = name[:80]
	}
	var b strings.Builder
	fmt.Fprintf(&b, "[Unit]\nDescription=Podploy application %s\nAfter=network-online.target\nWants=network-online.target\n\n", systemdEscape(name))
	fmt.Fprintf(&b, "[Container]\nImage=%s\nContainerName=podploy-app-%s\n", image, s.Slug)
	switch s.NetworkMode {
	case NetworkHost:
		b.WriteString("Network=host\n")
	case NetworkCustom:
		fmt.Fprintf(&b, "Network=%s\nPublishPort=%s:%d:%d\n", s.NetworkName, s.PublishAddress, s.HostPort, s.ContainerPort)
	default:
		fmt.Fprintf(&b, "PublishPort=%s:%d:%d\n", s.PublishAddress, s.HostPort, s.ContainerPort)
	}
	if s.NetworkMode != NetworkHost {
		for _, p := range s.ExtraPorts {
			fmt.Fprintf(&b, "PublishPort=%s:%s\n", s.PublishAddress, p)
		}
	}
	for _, v := range s.Volumes {
		fmt.Fprintf(&b, "Volume=%s\n", v)
	}
	fmt.Fprintf(&b, "EnvironmentFile=%s\n", envFile)
	var args []string
	if s.MemoryLimit != "" {
		args = append(args, "--memory="+s.MemoryLimit)
	}
	if s.CPULimit != "" {
		args = append(args, "--cpus="+s.CPULimit)
	}
	if len(args) > 0 {
		fmt.Fprintf(&b, "PodmanArgs=%s\n", strings.Join(args, " "))
	}
	if s.Command != "" {
		fmt.Fprintf(&b, "Exec=%s\n", systemdEscape(s.Command))
	}
	restart := s.RestartPolicy
	if restart == "" {
		restart = "always"
	}
	fmt.Fprintf(&b, "\n[Service]\nRestart=%s\nTimeoutStartSec=900\n\n[Install]\nWantedBy=default.target\n", restart)
	return b.String()
}

// BuildArgFlags renders --build-arg flags in a stable order.
func (s AppSpec) BuildArgFlags() []string {
	keys := make([]string, 0, len(s.BuildArgs))
	for k := range s.BuildArgs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := []string{}
	for _, k := range keys {
		out = append(out, "--build-arg", k+"="+s.BuildArgs[k])
	}
	return out
}

// MatchesPaths reports whether a push that changed files should deploy this
// app. With no watch paths every push matches; a push whose file list is
// unknown (empty) also matches, so nothing is skipped by accident.
func (s AppSpec) MatchesPaths(changed []string) bool {
	if len(s.WatchPaths) == 0 || len(changed) == 0 {
		return true
	}
	for _, f := range changed {
		f = strings.TrimPrefix(f, "/")
		for _, w := range s.WatchPaths {
			if f == w || strings.HasPrefix(f, w+"/") {
				return true
			}
		}
	}
	return false
}

// StaticDockerfile is the generated Dockerfile for the static build type: the
// build context is copied into a Caddy image that serves it on port.
func StaticDockerfile(baseImage string, port int) string {
	caddyfile := fmt.Sprintf(":%d {\\n\\troot * /srv\\n\\tencode zstd gzip\\n\\ttry_files {path} {path}/ /index.html\\n\\tfile_server\\n}\\n", port)
	return fmt.Sprintf("FROM %s\nCOPY . /srv\nRUN printf '%s' > /etc/caddy/Caddyfile\nEXPOSE %d\nCMD [\"caddy\", \"run\", \"--config\", \"/etc/caddy/Caddyfile\", \"--adapter\", \"caddyfile\"]\n", baseImage, caddyfile, port)
}
