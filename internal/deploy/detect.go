package deploy

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

// BuildAuto builds with the repository's Dockerfile when there is one, and
// otherwise generates a Dockerfile for the detected stack (Node.js, Python,
// Go or a static site).
const BuildAuto = "auto"

// Detected is the result of inspecting a build context without a Dockerfile.
type Detected struct {
	Kind       string // node, python, go, static
	Dockerfile string
	Notes      []string
}

var procfileWeb = regexp.MustCompile(`(?m)^web:\s*(.+)$`)

// DetectBuild inspects dir (the build context) and returns a generated
// Dockerfile. caddyImage is the base for static sites; port is the port the
// app must listen on (passed as $PORT).
func DetectBuild(dir, caddyImage string, port int, startCommand string) (Detected, error) {
	has := func(name string) bool { _, err := os.Stat(filepath.Join(dir, name)); return err == nil }
	read := func(name string) string { b, _ := os.ReadFile(filepath.Join(dir, name)); return string(b) }
	env := fmt.Sprintf("ENV PORT=%d HOST=0.0.0.0\nEXPOSE %d\n", port, port)
	procfile := ""
	if m := procfileWeb.FindStringSubmatch(read("Procfile")); m != nil {
		procfile = strings.TrimSpace(m[1])
	}
	shellCmd := func(cmd string) string {
		b, _ := json.Marshal([]string{"sh", "-c", cmd})
		return "CMD " + string(b) + "\n"
	}
	switch {
	case has("package.json"):
		var pkg struct {
			Scripts map[string]string `json:"scripts"`
			Engines map[string]string `json:"engines"`
			Main    string            `json:"main"`
		}
		_ = json.Unmarshal([]byte(read("package.json")), &pkg)
		install := "npm ci || npm install"
		notes := []string{"Node.js project (package.json)"}
		switch {
		case has("pnpm-lock.yaml"):
			install = "corepack enable && pnpm install --frozen-lockfile"
			notes = append(notes, "pnpm lockfile")
		case has("yarn.lock"):
			install = "corepack enable && yarn install --frozen-lockfile || yarn install"
			notes = append(notes, "yarn lockfile")
		case has("bun.lockb") || has("bun.lock"):
			install = "npm install -g bun && bun install"
			notes = append(notes, "bun lockfile")
		}
		start := startCommand
		switch {
		case start != "":
		case procfile != "":
			start = procfile
		case pkg.Scripts["start"] != "":
			start = "npm run start"
		case pkg.Main != "":
			start = "node " + pkg.Main
		case has("server.js"):
			start = "node server.js"
		case has("index.js"):
			start = "node index.js"
		default:
			return Detected{}, fmt.Errorf("Node.js project has no start script; add \"start\" to package.json scripts or set a start command in the app settings")
		}
		build := ""
		if pkg.Scripts["build"] != "" {
			build = "RUN npm run build\n"
			notes = append(notes, "runs npm run build")
		}
		notes = append(notes, "start: "+start)
		df := "FROM docker.io/library/node:22-alpine\nWORKDIR /app\nCOPY . .\nRUN " + install + "\n" + build + "ENV NODE_ENV=production\n" + env + shellCmd(start)
		return Detected{Kind: "node", Dockerfile: df, Notes: notes}, nil
	case has("requirements.txt") || has("pyproject.toml"):
		install := "pip install --no-cache-dir -r requirements.txt"
		notes := []string{"Python project"}
		if !has("requirements.txt") {
			install = "pip install --no-cache-dir ."
			notes[0] += " (pyproject.toml)"
		} else {
			notes[0] += " (requirements.txt)"
		}
		start := startCommand
		reqs := strings.ToLower(read("requirements.txt") + read("pyproject.toml"))
		switch {
		case start != "":
		case procfile != "":
			start = procfile
		case has("manage.py") && strings.Contains(reqs, "gunicorn"):
			module := djangoModule(dir)
			if module == "" {
				return Detected{}, fmt.Errorf("Django project: could not find the WSGI module; set a start command such as gunicorn mysite.wsgi")
			}
			start = "gunicorn " + module + " --bind 0.0.0.0:$PORT"
		case has("main.py") && strings.Contains(reqs, "uvicorn"):
			start = "uvicorn main:app --host 0.0.0.0 --port $PORT"
		case has("app.py") && strings.Contains(reqs, "gunicorn"):
			start = "gunicorn app:app --bind 0.0.0.0:$PORT"
		case has("main.py"):
			start = "python main.py"
		case has("app.py"):
			start = "python app.py"
		default:
			return Detected{}, fmt.Errorf("Python project: could not tell how to start it; add a Procfile with a web: line or set a start command in the app settings")
		}
		notes = append(notes, "start: "+start)
		df := "FROM docker.io/library/python:3.12-slim\nWORKDIR /app\nENV PYTHONUNBUFFERED=1 PIP_DISABLE_PIP_VERSION_CHECK=1\nCOPY . .\nRUN " + install + "\n" + env + shellCmd(start)
		return Detected{Kind: "python", Dockerfile: df, Notes: notes}, nil
	case has("go.mod"):
		start := "/app/server"
		if startCommand != "" {
			start = startCommand
		}
		df := "FROM docker.io/library/golang:1.24-alpine AS build\nWORKDIR /src\nCOPY . .\nRUN go mod download && CGO_ENABLED=0 go build -trimpath -ldflags='-s -w' -o /out/server .\n\nFROM docker.io/library/alpine:3.21\nRUN apk add --no-cache ca-certificates tzdata\nCOPY --from=build /out/server /app/server\n" + env + shellCmd(start)
		return Detected{Kind: "go", Dockerfile: df, Notes: []string{"Go module (go.mod), builds the package at the repository root"}}, nil
	case has("index.html"):
		return Detected{Kind: "static", Dockerfile: StaticDockerfile(caddyImage, port), Notes: []string{"static site (index.html)"}}, nil
	}
	return Detected{}, fmt.Errorf("no Dockerfile, and the project type was not recognised (looked for package.json, requirements.txt, pyproject.toml, go.mod, index.html). Add a Dockerfile or choose another build type")
}

// djangoModule finds "<project>.wsgi" next to manage.py.
func djangoModule(dir string) string {
	matches, _ := filepath.Glob(filepath.Join(dir, "*", "wsgi.py"))
	if len(matches) == 1 {
		return filepath.Base(filepath.Dir(matches[0])) + ".wsgi"
	}
	return ""
}
