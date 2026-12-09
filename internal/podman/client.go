package podman

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

type Client struct{ Binary string }
type Result struct {
	Output   string
	ExitCode int
}

func (c Client) Run(ctx context.Context, timeout time.Duration, stdin string, args ...string) (Result, error) {
	if c.Binary == "" {
		c.Binary = "podman"
	}
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, c.Binary, args...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			code = ee.ExitCode()
		} else if ctx.Err() != nil {
			return Result{Output: out.String(), ExitCode: -1}, fmt.Errorf("podman command timed out: %w", ctx.Err())
		} else {
			return Result{Output: out.String(), ExitCode: -1}, err
		}
	}
	return Result{Output: out.String(), ExitCode: code}, err
}
func (c Client) Must(ctx context.Context, args ...string) (string, error) {
	r, err := c.Run(ctx, 2*time.Minute, "", args...)
	if err != nil {
		return r.Output, err
	}
	if r.ExitCode != 0 {
		return r.Output, fmt.Errorf("podman %s failed: %s", strings.Join(args, " "), strings.TrimSpace(r.Output))
	}
	return r.Output, nil
}
func (c Client) JSON(ctx context.Context, args ...string) ([]map[string]any, error) {
	out, err := c.Must(ctx, args...)
	if err != nil {
		return nil, err
	}
	rows := make([]map[string]any, 0)
	if strings.TrimSpace(out) == "" {
		return rows, nil
	}
	if err := json.Unmarshal([]byte(out), &rows); err != nil {
		return nil, fmt.Errorf("parse podman JSON: %w; output=%s", err, out)
	}
	return rows, nil
}
func (c Client) Info(ctx context.Context) (map[string]any, error) {
	out, err := c.Must(ctx, "info", "--format", "json")
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		return nil, err
	}
	return m, nil
}
func (c Client) CheckRootless(ctx context.Context) error {
	out, err := c.Must(ctx, "info", "--format", "{{.Host.Security.Rootless}}")
	if err != nil {
		return err
	}
	if strings.TrimSpace(out) != "true" {
		return fmt.Errorf("Podman is not running rootless (reported %q)", strings.TrimSpace(out))
	}
	return nil
}
func (c Client) Containers(ctx context.Context) ([]map[string]any, error) {
	return c.JSON(ctx, "ps", "-a", "--format", "json")
}
func (c Client) Images(ctx context.Context) ([]map[string]any, error) {
	return c.JSON(ctx, "images", "--format", "json")
}
func (c Client) Volumes(ctx context.Context) ([]map[string]any, error) {
	return c.JSON(ctx, "volume", "ls", "--format", "json")
}
func (c Client) Networks(ctx context.Context) ([]map[string]any, error) {
	return c.JSON(ctx, "network", "ls", "--format", "json")
}
func (c Client) Stats(ctx context.Context) ([]map[string]any, error) {
	return c.JSON(ctx, "stats", "--no-stream", "--format", "json")
}
func (c Client) Logs(ctx context.Context, name string, tail int) (string, error) {
	if tail < 1 || tail > 5000 {
		tail = 300
	}
	return c.Must(ctx, "logs", "--tail", fmt.Sprint(tail), name)
}
func (c Client) Exec(ctx context.Context, container string, argv []string) (string, error) {
	if len(argv) == 0 || len(argv) > 8 {
		return "", errors.New("provide 1 to 8 command arguments")
	}
	allowed := map[string]bool{"id": true, "pwd": true, "ls": true, "ps": true, "df": true, "du": true, "whoami": true, "uname": true, "cat": true, "head": true, "tail": true, "date": true, "env": true, "printenv": true, "getent": true, "ip": true, "ss": true, "netstat": true, "top": true}
	if !allowed[argv[0]] {
		return "", fmt.Errorf("command %q is not allowed in the web console", argv[0])
	}
	for _, a := range argv {
		if strings.ContainsAny(a, "\x00\n\r") {
			return "", errors.New("invalid command argument")
		}
	}
	args := append([]string{"exec", container}, argv...)
	return c.Must(ctx, args...)
}
func (c Client) RunWithEnvInput(ctx context.Context, timeout time.Duration, stdin string, env []string, args ...string) (string, error) {
	if c.Binary == "" {
		c.Binary = "podman"
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Binary, args...)
	cmd.Env = append(os.Environ(), env...)
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			return out.String(), fmt.Errorf("command timed out: %w", ctx.Err())
		}
		return out.String(), fmt.Errorf("podman %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}

func (c Client) RunWithEnv(ctx context.Context, timeout time.Duration, env []string, args ...string) (string, error) {
	if c.Binary == "" {
		c.Binary = "podman"
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Binary, args...)
	cmd.Env = append(os.Environ(), env...)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	if err != nil {
		if ctx.Err() != nil {
			return out.String(), fmt.Errorf("command timed out: %w", ctx.Err())
		}
		return out.String(), fmt.Errorf("podman %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(out.String()))
	}
	return out.String(), nil
}
