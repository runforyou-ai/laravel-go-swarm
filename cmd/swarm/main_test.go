package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/runforyou-ai/laravel-go-swarm/deploy"
)

func setupSampleProject(t *testing.T) string {
	t.Helper()

	dir := t.TempDir()
	appYAML := `
app: demo-app
image: ghcr.io/example/demo-app
services:
  web:
    command: ["serve"]
    port: 8080
    streaming: true
tasks:
  migrate:
    description: Run database migrations
    container: ["migrate", "--force"]
stories:
  release-db:
    - migrate
`
	if err := os.WriteFile(filepath.Join(dir, "swarm.yaml"), []byte(strings.TrimSpace(appYAML)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prodDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(prodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	prodYAML := "host: root@127.0.0.1\ndomain: demo.example.com\nacme_email: ops@example.com\n"
	if err := os.WriteFile(filepath.Join(prodDir, "swarm.yaml"), []byte(prodYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, ".env"), []byte("APP_ENV=production\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestCLIHelpTasksAndRender(t *testing.T) {
	dir := setupSampleProject(t)
	cfgPath := filepath.Join(dir, "swarm.yaml")

	var out, errOut bytes.Buffer
	d := &deploy.Deployer{Stdout: &out, Stderr: &errOut}

	if err := run(context.Background(), []string{"--help"}, d, &out, &errOut); err != nil {
		t.Fatalf("help: %v", err)
	}
	if !strings.Contains(out.String(), "Usage: swarm <command>") {
		t.Fatalf("unexpected help output: %s", out.String())
	}

	out.Reset()
	if err := run(context.Background(), []string{"tasks", "-c", cfgPath, "--format", "json"}, d, &out, &errOut); err != nil {
		t.Fatalf("tasks json: %v", err)
	}
	var parsed map[string]any
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid tasks json: %v\n%s", err, out.String())
	}
	if parsed["app"] != "demo-app" {
		t.Fatalf("unexpected app in tasks json: %+v", parsed)
	}

	out.Reset()
	if err := run(context.Background(), []string{"render", "-c", cfgPath, "-t", "prod"}, d, &out, &errOut); err != nil {
		t.Fatalf("render stack: %v", err)
	}
	if !strings.Contains(out.String(), "target: /app/.env") || !strings.Contains(out.String(), "flushinterval=-1") {
		t.Fatalf("unexpected rendered stack:\n%s", out.String())
	}

	out.Reset()
	if err := run(context.Background(), []string{"render", "-c", cfgPath, "-t", "prod", "--traefik"}, d, &out, &errOut); err != nil {
		t.Fatalf("render traefik: %v", err)
	}
	if !strings.Contains(out.String(), "traefik:v3.8") {
		t.Fatalf("unexpected traefik output:\n%s", out.String())
	}
}

type mockExec struct {
	lastName string
	lastArgs []string
}

func (m *mockExec) Run(_ context.Context, spec deploy.CmdSpec) (deploy.CmdResult, error) {
	m.lastName = spec.Name
	m.lastArgs = append([]string(nil), spec.Args...)
	if len(spec.Args) > 2 && spec.Args[2] == "service" && spec.Args[3] == "inspect" {
		return deploy.CmdResult{Stdout: "ghcr.io/example/demo-app:sha-1111111\n"}, nil
	}
	return deploy.CmdResult{}, nil
}

func TestCLILogsAndRunFlexibleFlagOrder(t *testing.T) {
	dir := setupSampleProject(t)
	cfgPath := filepath.Join(dir, "swarm.yaml")

	exec := &mockExec{}
	var out bytes.Buffer
	d := &deploy.Deployer{Exec: exec, Stdout: io.Discard, Stderr: io.Discard}

	if err := run(context.Background(), []string{"logs", "web", "-c", cfgPath, "-t", "prod", "-F", "--tail", "50"}, d, &out, &out); err != nil {
		t.Fatalf("logs: %v", err)
	}
	joined := strings.Join(exec.lastArgs, " ")
	if !strings.Contains(joined, "service logs --follow --tail 50 demo-app_web") {
		t.Fatalf("unexpected docker logs args: %q", joined)
	}

	out.Reset()
	if err := run(context.Background(), []string{"run", "migrate", "-c", cfgPath, "-t", "prod", "--", "--pretend"}, d, &out, &out); err != nil {
		t.Fatalf("run task: %v", err)
	}
	joined = strings.Join(exec.lastArgs, " ")
	if !strings.Contains(joined, "ghcr.io/example/demo-app:sha-1111111 migrate --force --pretend") {
		t.Fatalf("unexpected run task args: %q", joined)
	}
}

func TestCLIBuildTextAndJSON(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte("FROM scratch\nCOPY app /app\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	appYAML := `
app: demo-direct
build:
  mode: direct
  command: true
services:
  web:
    command: ["serve"]
    port: 8080
`
	if err := os.WriteFile(filepath.Join(dir, "swarm.yaml"), []byte(strings.TrimSpace(appYAML)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prodDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(prodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, "swarm.yaml"), []byte("host: root@127.0.0.1\ndomain: demo.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	exec := &fakeBuildExec{}
	d := &deploy.Deployer{Exec: exec, Stdout: io.Discard, Stderr: io.Discard}
	cfgPath := filepath.Join(dir, "swarm.yaml")

	var out, errOut bytes.Buffer
	if err := run(context.Background(), []string{"build", "-c", cfgPath, "-t", "prod"}, d, &out, &errOut); err != nil {
		t.Fatalf("build text: %v", err)
	}
	gotTag := strings.TrimSpace(out.String())
	if !strings.HasPrefix(gotTag, "demo-direct:sha-beeff00-") {
		t.Fatalf("unexpected build tag output: %q", gotTag)
	}

	out.Reset()
	if err := run(context.Background(), []string{"build", "-c", cfgPath, "-t", "prod", "--format", "json"}, d, &out, &errOut); err != nil {
		t.Fatalf("build json: %v", err)
	}
	var parsed deploy.BuildResult
	if err := json.Unmarshal(out.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid build json: %v\n%s", err, out.String())
	}
	if !parsed.Reused || parsed.Image != gotTag {
		t.Fatalf("unexpected build json: %+v", parsed)
	}
}

type fakeBuildExec struct {
	built bool
}

func (f *fakeBuildExec) Run(_ context.Context, spec deploy.CmdSpec) (deploy.CmdResult, error) {
	if spec.Name == "git" {
		return deploy.CmdResult{Stdout: "beeff00\n"}, nil
	}
	if spec.Name == "docker" && len(spec.Args) > 2 && spec.Args[2] == "image" && spec.Args[3] == "inspect" {
		if f.built {
			return deploy.CmdResult{Stdout: "sha256:cached\n"}, nil
		}
		return CmdResultErr()
	}
	if spec.Name == "docker" && len(spec.Args) > 2 && spec.Args[2] == "buildx" {
		f.built = true
	}
	return deploy.CmdResult{}, nil
}

func CmdResultErr() (deploy.CmdResult, error) {
	return deploy.CmdResult{}, os.ErrNotExist
}
