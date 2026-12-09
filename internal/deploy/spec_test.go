package deploy

import (
	"strings"
	"testing"
)

func baseSpec() AppSpec {
	return AppSpec{Name: "Web", Slug: "web", SourceType: SourceGit, RepoID: 1, Branch: "main", ContainerPort: 8000, HostPort: 20080}
}

func TestNormalizeDefaults(t *testing.T) {
	s := baseSpec()
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	if s.Dockerfile != "Dockerfile" || s.BuildContext != "." || s.NetworkMode != NetworkBridge || s.PublishAddress != "127.0.0.1" || s.RestartPolicy != "always" {
		t.Fatalf("unexpected defaults: %+v", s)
	}
}

func TestNormalizeRejectsBadInput(t *testing.T) {
	cases := map[string]func(*AppSpec){
		"dockerfile outside repo": func(s *AppSpec) { s.Dockerfile = "../Dockerfile" },
		"absolute context":        func(s *AppSpec) { s.BuildContext = "/etc" },
		"no repo":                 func(s *AppSpec) { s.RepoID = 0 },
		"bad image":               func(s *AppSpec) { s.SourceType = SourceImage; s.Image = "nginx; rm -rf /" },
		"custom without network":  func(s *AppSpec) { s.NetworkMode = NetworkCustom },
		"host port mismatch":      func(s *AppSpec) { s.NetworkMode = NetworkHost },
		"publish anywhere":        func(s *AppSpec) { s.PublishAddress = "10.0.0.5" },
		"bad extra port":          func(s *AppSpec) { s.ExtraPorts = []string{"80:80"} },
		"duplicate port":          func(s *AppSpec) { s.ExtraPorts = []string{"20080:9000"} },
		"volume traversal":        func(s *AppSpec) { s.Volumes = []string{"/srv/../etc:/data"} },
		"volume root":             func(s *AppSpec) { s.Volumes = []string{"/:/host"} },
		"volume option":           func(s *AppSpec) { s.Volumes = []string{"data:/data:z"} },
		"restart policy":          func(s *AppSpec) { s.RestartPolicy = "sometimes" },
		"memory":                  func(s *AppSpec) { s.MemoryLimit = "lots" },
		"cpu":                     func(s *AppSpec) { s.CPULimit = "-1" },
		"multiline command":       func(s *AppSpec) { s.Command = "a\nb" },
		"env name":                func(s *AppSpec) { s.Env = map[string]string{"BAD-NAME": "x"} },
		"build arg newline":       func(s *AppSpec) { s.BuildArgs = map[string]string{"A": "x\ny"} },
	}
	for name, mutate := range cases {
		s := baseSpec()
		mutate(&s)
		if err := s.Normalize(); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestQuadletBridgeWithEverything(t *testing.T) {
	s := baseSpec()
	s.PublishAddress = "0.0.0.0"
	s.ExtraPorts = []string{"5353:53/udp", "8443:443"}
	s.Volumes = []string{"web-data:/app/data", "/srv/uploads:/uploads:ro"}
	s.RestartPolicy = "on-failure"
	s.MemoryLimit = "512M"
	s.CPULimit = "1.5"
	s.Command = "node server.js --port=$PORT --pct=50%"
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	q := s.Quadlet("localhost/podploy-web:abc", "/data/apps/web/app.env")
	for _, want := range []string{
		"Image=localhost/podploy-web:abc\n",
		"ContainerName=podploy-app-web\n",
		"PublishPort=0.0.0.0:20080:8000\n",
		"PublishPort=0.0.0.0:5353:53/udp\n",
		"PublishPort=0.0.0.0:8443:443/tcp\n",
		"Volume=web-data:/app/data\n",
		"Volume=/srv/uploads:/uploads:ro\n",
		"EnvironmentFile=/data/apps/web/app.env\n",
		"PodmanArgs=--memory=512m --cpus=1.5\n",
		"Exec=node server.js --port=$$PORT --pct=50%%\n",
		"Restart=on-failure\n",
	} {
		if !strings.Contains(q, want) {
			t.Errorf("Quadlet missing %q:\n%s", want, q)
		}
	}
	if strings.Contains(q, "Network=") {
		t.Error("default bridge must not set Network=")
	}
}

func TestQuadletNetworks(t *testing.T) {
	s := baseSpec()
	s.NetworkMode, s.NetworkName = NetworkCustom, "backend"
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	q := s.Quadlet("img", "/env")
	if !strings.Contains(q, "Network=backend\n") || !strings.Contains(q, "PublishPort=127.0.0.1:20080:8000\n") {
		t.Fatalf("custom network Quadlet:\n%s", q)
	}
	s = baseSpec()
	s.NetworkMode, s.HostPort, s.ContainerPort = NetworkHost, 9000, 9000
	s.ExtraPorts = []string{"9443:443"}
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	q = s.Quadlet("img", "/env")
	if !strings.Contains(q, "Network=host\n") || strings.Contains(q, "PublishPort") {
		t.Fatalf("host network Quadlet must not publish ports:\n%s", q)
	}
}

func TestImageSourceClearsGitFields(t *testing.T) {
	s := baseSpec()
	s.SourceType, s.Image = SourceImage, "ghcr.io/org/app:1.2"
	if err := s.Normalize(); err != nil {
		t.Fatal(err)
	}
	if s.RepoID != 0 || s.Branch != "" || s.Dockerfile != "" {
		t.Fatalf("git fields kept for image app: %+v", s)
	}
}

func TestEnvFileRoundTrip(t *testing.T) {
	in := map[string]string{"B": `quote " and \ slash`, "A": "x=y", "EMPTY": ""}
	text, err := FormatEnvFile(in)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(text, "A=") {
		t.Fatalf("env file should be sorted: %q", text)
	}
	out := ParseEnvFile(text)
	for k, v := range in {
		if out[k] != v {
			t.Errorf("%s: got %q want %q", k, out[k], v)
		}
	}
}

func TestBuildArgFlagsSorted(t *testing.T) {
	s := AppSpec{BuildArgs: map[string]string{"Z": "1", "A": "2"}}
	got := strings.Join(s.BuildArgFlags(), " ")
	if got != "--build-arg A=2 --build-arg Z=1" {
		t.Fatal(got)
	}
}

func TestMatchesPathsAndStaticDockerfile(t *testing.T) {
	s := AppSpec{WatchPaths: []string{"services/api"}}
	if !s.MatchesPaths([]string{"services/api/main.go"}) || s.MatchesPaths([]string{"services/apiary/x"}) || !s.MatchesPaths(nil) {
		t.Fatal("watch path matching is wrong")
	}
	if !(AppSpec{}).MatchesPaths([]string{"anything"}) {
		t.Fatal("no watch paths must match every push")
	}
	df := StaticDockerfile("docker.io/library/caddy:2-alpine", 8080)
	if !strings.Contains(df, "FROM docker.io/library/caddy:2-alpine") || !strings.Contains(df, ":8080 {") || !strings.Contains(df, "COPY . /srv") {
		t.Fatalf("unexpected static Dockerfile:\n%s", df)
	}
}
