package deploy

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

type recordedCall struct {
	Name  string
	Args  []string
	Env   []string
	Dir   string
	Stdin string
}

type fakeExecutor struct {
	mu      sync.Mutex
	calls   []recordedCall
	handler func(spec CmdSpec, stdin string) (CmdResult, error)
}

func (f *fakeExecutor) Run(_ context.Context, spec CmdSpec) (CmdResult, error) {
	var stdin string
	if spec.Stdin != nil {
		b, err := io.ReadAll(spec.Stdin)
		if err != nil {
			return CmdResult{}, err
		}
		stdin = string(b)
	}

	f.mu.Lock()
	f.calls = append(f.calls, recordedCall{
		Name:  spec.Name,
		Args:  slices.Clone(spec.Args),
		Env:   slices.Clone(spec.Env),
		Dir:   spec.Dir,
		Stdin: stdin,
	})
	f.mu.Unlock()

	if f.handler != nil {
		return f.handler(spec, stdin)
	}
	return CmdResult{}, nil
}

func writeTestRepo(t *testing.T, withSecondTarget bool) string {
	t.Helper()

	dir := t.TempDir()
	appYAML := `
app: example-app
image: ghcr.io/example/example-app
platform: linux/amd64
services:
  web:
    command: ["serve"]
    port: 8080
    streaming: true
    shutdown_timeout: 120s
    drain_delay: 2s
  scheduler:
    command: ["schedule:work"]
    singleton: true
hooks:
  pre_deploy:
    - container: ["db:prepare"]
    - container: ["migrate", "--force"]
tasks:
  prepare-db:
    description: Prepare database schema
    container: ["db:prepare"]
  migrate:
    description: Run Laravel migrations
    container: ["migrate", "--force"]
  host-uptime:
    description: Check manager uptime
    shell: "uptime"
  echo-local:
    description: Print local metadata
    local: "echo $SWARM_APP:$SWARM_TARGET"
stories:
  full-migrate:
    - prepare-db
    - migrate
`
	if err := os.WriteFile(filepath.Join(dir, "swarm.yaml"), []byte(strings.TrimSpace(appYAML)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	prodDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(prodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	prodYAML := `
host: root@203.0.113.10
domain: app.example.com
extra_domains:
  - api.example.com
acme_email: ops@example.com
env_file: .env
replicas: 2
`
	if err := os.WriteFile(filepath.Join(prodDir, "swarm.yaml"), []byte(strings.TrimSpace(prodYAML)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, ".env"), []byte("APP_ENV=production\nDATABASE_URL=\"postgres://user:p@ss/db?sslmode=disable\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if withSecondTarget {
		stagingDir := filepath.Join(dir, "deploy", "targets", "staging")
		if err := os.MkdirAll(stagingDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(stagingDir, "swarm.yaml"), []byte("host: root@10.0.0.2\ndomain: staging.example.com\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	return dir
}

func TestLoadAndSelectTarget(t *testing.T) {
	t.Parallel()

	singleRepo := writeTestRepo(t, false)
	cfg, err := Load(filepath.Join(singleRepo, "swarm.yaml"), "", "")
	if err != nil {
		t.Fatalf("Load auto-select: %v", err)
	}
	if cfg.TargetName != "prod" {
		t.Fatalf("got TargetName %q, want prod", cfg.TargetName)
	}
	if cfg.EffectiveReplicas("web") != 2 {
		t.Fatalf("got web replicas %d, want 2", cfg.EffectiveReplicas("web"))
	}
	if cfg.EffectiveReplicas("scheduler") != 1 {
		t.Fatalf("got scheduler replicas %d, want 1", cfg.EffectiveReplicas("scheduler"))
	}
	if cfg.App.Services["web"].StopGracePeriod.DurationValue() != 150*time.Second {
		t.Fatalf("got web stop_grace_period %s, want 150s", cfg.App.Services["web"].StopGracePeriod.DurationValue())
	}

	multiRepo := writeTestRepo(t, true)
	if _, err := Load(filepath.Join(multiRepo, "swarm.yaml"), "", ""); err == nil || !strings.Contains(err.Error(), "multiple targets found") {
		t.Fatalf("expected multiple targets error, got %v", err)
	}
	if _, err := Load(filepath.Join(multiRepo, "swarm.yaml"), "", "staging"); err != nil {
		t.Fatalf("Load staging: %v", err)
	}
}

func TestRenderTraefikAndStackValidYAML(t *testing.T) {
	t.Parallel()

	repo := writeTestRepo(t, false)
	cfg, err := Load(filepath.Join(repo, "swarm.yaml"), "", "prod")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	traefikYAML, err := RenderTraefik(cfg)
	if err != nil {
		t.Fatalf("RenderTraefik: %v", err)
	}
	var parsedTraefik map[string]any
	if err := yaml.Unmarshal([]byte(traefikYAML), &parsedTraefik); err != nil {
		t.Fatalf("Traefik YAML invalid: %v\n%s", err, traefikYAML)
	}
	if !strings.Contains(traefikYAML, "--certificatesresolvers.letsencrypt.acme.email=ops@example.com") {
		t.Fatalf("missing ACME email in Traefik YAML:\n%s", traefikYAML)
	}
	if !strings.Contains(traefikYAML, "--providers.swarm.refreshseconds=2s") {
		t.Fatalf("missing Swarm refreshseconds in Traefik YAML:\n%s", traefikYAML)
	}

	stackYAML, err := RenderStack(cfg, "ghcr.io/example/example-app:sha-abc1234", "example-app_env_12345678")
	if err != nil {
		t.Fatalf("RenderStack: %v", err)
	}
	var parsedStack map[string]any
	if err := yaml.Unmarshal([]byte(stackYAML), &parsedStack); err != nil {
		t.Fatalf("Stack YAML invalid: %v\n%s", err, stackYAML)
	}

	for _, want := range []string{
		"target: /app/.env",
		"order: start-first",
		"order: stop-first",
		"disable: true",
		"flushinterval=-1",
		"loadbalancer.healthcheck.path=/up",
		"loadbalancer.healthcheck.interval=1s",
		"loadbalancer.healthcheck.timeout=1s",
		"Host(`app.example.com`) || Host(`api.example.com`)",
		"name: example-app_env_12345678",
	} {
		if !strings.Contains(stackYAML, want) {
			t.Fatalf("expected %q in rendered stack YAML:\n%s", want, stackYAML)
		}
	}
}

func TestDeployHappyPathAndPruning(t *testing.T) {
	t.Parallel()

	repo := writeTestRepo(t, false)
	cfg, err := Load(filepath.Join(repo, "swarm.yaml"), "", "prod")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}

	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/up" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer healthSrv.Close()
	cfg.Target.HealthURL = healthSrv.URL + "/up"

	envBytes, err := os.ReadFile(cfg.Target.EnvFile)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(envBytes)
	wantSecret := "example-app_env_" + hex.EncodeToString(sum[:4])

	var sawNormalizedEnv string
	exec := &fakeExecutor{
		handler: func(spec CmdSpec, _ string) (CmdResult, error) {
			if spec.Name == "git" {
				return CmdResult{Stdout: "deadbee\n"}, nil
			}
			if spec.Name == "docker" && slices.Contains(spec.Args, "secret") && slices.Contains(spec.Args, "ls") {
				if slices.Contains(spec.Args, "name="+wantSecret) {
					return CmdResult{Stdout: ""}, nil
				}
				return CmdResult{Stdout: "2026-12-08 04:00:00\t" + wantSecret + "\n2026-12-08 03:00:00\texample-app_env_00000003\n2026-12-08 02:00:00\texample-app_env_00000002\n2026-12-08 01:00:00\texample-app_env_00000001\n"}, nil
			}
			if spec.Name == "docker" && slices.Contains(spec.Args, "run") {
				if idx := slices.Index(spec.Args, "--env-file"); idx >= 0 && idx+1 < len(spec.Args) {
					b, err := os.ReadFile(spec.Args[idx+1])
					if err != nil {
						return CmdResult{}, err
					}
					sawNormalizedEnv = string(b)
				}
			}
			return CmdResult{}, nil
		},
	}

	d := &Deployer{
		Exec:   exec,
		Stdout: io.Discard,
		Stderr: io.Discard,
	}
	res, err := d.Deploy(context.Background(), cfg, DeployOptions{
		HealthTimeout:  time.Second,
		HealthInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Deploy: %v", err)
	}

	if res.Image != "ghcr.io/example/example-app:sha-deadbee" {
		t.Fatalf("unexpected image %q", res.Image)
	}
	if res.SecretName != wantSecret {
		t.Fatalf("unexpected secret %q, want %q", res.SecretName, wantSecret)
	}
	if !slices.Equal(res.PrunedSecrets, []string{"example-app_env_00000001"}) {
		t.Fatalf("unexpected pruned secrets: %v", res.PrunedSecrets)
	}
	if !strings.Contains(sawNormalizedEnv, "DATABASE_URL=postgres://user:p@ss/db?sslmode=disable\n") {
		t.Fatalf("expected unquoted normalized DATABASE_URL in temp env file, got:\n%s", sawNormalizedEnv)
	}

	deployedStack := false
	createdSecret := false
	for _, call := range exec.calls {
		if call.Name == "docker" && slices.Contains(call.Args, "secret") && slices.Contains(call.Args, "create") {
			createdSecret = true
			if call.Stdin != string(envBytes) {
				t.Fatalf("secret stdin mismatch")
			}
		}
		if call.Name == "docker" && slices.Contains(call.Args, "stack") && slices.Contains(call.Args, "deploy") {
			deployedStack = true
			if !strings.Contains(call.Stdin, "target: /app/.env") {
				t.Fatalf("stack deploy stdin missing /app/.env mount:\n%s", call.Stdin)
			}
		}
	}
	if !createdSecret || !deployedStack {
		t.Fatalf("expected secret create (%v) and stack deploy (%v)", createdSecret, deployedStack)
	}
}

func TestDeployAbortsWhenPreDeployHookFails(t *testing.T) {
	t.Parallel()

	repo := writeTestRepo(t, false)
	cfg, err := Load(filepath.Join(repo, "swarm.yaml"), "", "prod")
	if err != nil {
		t.Fatal(err)
	}

	exec := &fakeExecutor{
		handler: func(spec CmdSpec, _ string) (CmdResult, error) {
			if spec.Name == "docker" && slices.Contains(spec.Args, "run") {
				return CmdResult{Stderr: "migration failed"}, errors.New("exit status 1")
			}
			return CmdResult{}, nil
		},
	}

	d := &Deployer{Exec: exec, Stdout: io.Discard, Stderr: io.Discard}
	_, err = d.Deploy(context.Background(), cfg, DeployOptions{
		Image:      "ghcr.io/example/example-app:sha-1234567",
		SkipHealth: true,
	})
	if err == nil || !strings.Contains(err.Error(), "pre_deploy hook failed") {
		t.Fatalf("expected pre_deploy error, got %v", err)
	}

	for _, call := range exec.calls {
		if call.Name == "docker" && slices.Contains(call.Args, "stack") && slices.Contains(call.Args, "deploy") {
			t.Fatal("stack deploy must not run after pre_deploy failure")
		}
	}
}

func TestInitHostRollbackStatusAndRunTask(t *testing.T) {
	t.Parallel()

	repo := writeTestRepo(t, false)
	cfg, err := Load(filepath.Join(repo, "swarm.yaml"), "", "prod")
	if err != nil {
		t.Fatal(err)
	}

	exec := &fakeExecutor{
		handler: func(spec CmdSpec, _ string) (CmdResult, error) {
			if spec.Name == "docker" && slices.Contains(spec.Args, "service") && slices.Contains(spec.Args, "inspect") {
				return CmdResult{Stdout: "ghcr.io/example/example-app:sha-live123\n"}, nil
			}
			if spec.Name == "docker" && slices.Contains(spec.Args, "services") {
				return CmdResult{Stdout: `{"ID":"svc1","Name":"example-app_web","Mode":"replicated","Replicas":"1/1","Image":"ghcr.io/example/example-app:sha-live123","Ports":""}` + "\n"}, nil
			}
			if spec.Name == "docker" && slices.Contains(spec.Args, "ps") {
				return CmdResult{Stdout: `{"ID":"task1","Name":"example-app_web.1","Image":"ghcr.io/example/example-app:sha-live123","Node":"prod-1","DesiredState":"Running","CurrentState":"Running 1m ago","Error":""}` + "\n"}, nil
			}
			return CmdResult{}, nil
		},
	}

	d := &Deployer{Exec: exec, Stdout: io.Discard, Stderr: io.Discard}

	if _, err := d.InitHost(context.Background(), cfg); err != nil {
		t.Fatalf("InitHost: %v", err)
	}

	status, err := d.Status(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(status.Services) != 1 || status.Services[0].Name != "example-app_web" || len(status.Tasks) != 1 {
		t.Fatalf("unexpected status: %+v", status)
	}

	rb, err := d.Rollback(context.Background(), cfg, "")
	if err != nil {
		t.Fatalf("Rollback: %v", err)
	}
	if !slices.Equal(rb.Services, []string{"example-app_web", "example-app_scheduler"}) {
		t.Fatalf("unexpected rollback services: %v", rb.Services)
	}

	storyRes, err := d.RunTask(context.Background(), cfg, "full-migrate", RunTaskOptions{})
	if err != nil {
		t.Fatalf("RunTask story: %v", err)
	}
	if storyRes.Kind != "story" || storyRes.Image != "ghcr.io/example/example-app:sha-live123" || !slices.Equal(storyRes.Steps, []string{"prepare-db", "migrate"}) {
		t.Fatalf("unexpected story result: %+v", storyRes)
	}

	shellRes, err := d.RunTask(context.Background(), cfg, "host-uptime", RunTaskOptions{})
	if err != nil {
		t.Fatalf("RunTask shell: %v", err)
	}
	if shellRes.Kind != "task" {
		t.Fatalf("expected task kind, got %q", shellRes.Kind)
	}
}

func TestDeployDryRunDoesNotMutate(t *testing.T) {
	t.Parallel()

	repo := writeTestRepo(t, false)
	cfg, err := Load(filepath.Join(repo, "swarm.yaml"), "", "prod")
	if err != nil {
		t.Fatal(err)
	}

	exec := &fakeExecutor{
		handler: func(spec CmdSpec, _ string) (CmdResult, error) {
			if spec.Name == "git" {
				return CmdResult{Stdout: "cafe123\n"}, nil
			}
			return CmdResult{}, nil
		},
	}
	d := &Deployer{Exec: exec, Stdout: io.Discard, Stderr: io.Discard}
	res, err := d.Deploy(context.Background(), cfg, DeployOptions{DryRun: true})
	if err != nil {
		t.Fatalf("Deploy DryRun: %v", err)
	}
	if !res.DryRun || res.Image != "ghcr.io/example/example-app:sha-cafe123" || !strings.Contains(res.StackYAML, "target: /app/.env") {
		t.Fatalf("unexpected DryRun result: %+v", res)
	}
	for _, call := range exec.calls {
		if call.Name == "docker" {
			t.Fatalf("dry-run must not invoke docker, got call: %+v", call)
		}
	}
}

func TestInitHostPureDockerAndTargetPlatform(t *testing.T) {
	t.Parallel()

	repo := writeTestRepo(t, false)
	cfg, err := Load(filepath.Join(repo, "swarm.yaml"), "", "prod")
	if err != nil {
		t.Fatal(err)
	}
	cfg.Target.Platform = "linux/arm64"
	cfg.Target.AdvertiseAddr = "10.0.0.10"
	if got := cfg.EffectivePlatform(); got != "linux/arm64" {
		t.Fatalf("EffectivePlatform = %q, want linux/arm64", got)
	}

	// 场景 1：Swarm 未初始化且 edge 网络不存在时，全流程经 docker -H ssh:// 完成初始化并带 --advertise-addr。
	freshExec := &fakeExecutor{
		handler: func(spec CmdSpec, _ string) (CmdResult, error) {
			if spec.Name == "docker" && slices.Contains(spec.Args, "info") {
				return CmdResult{Stdout: "inactive\n"}, nil
			}
			return CmdResult{}, nil
		},
	}
	freshRes, err := (&Deployer{Exec: freshExec, Stdout: io.Discard, Stderr: io.Discard}).InitHost(context.Background(), cfg)
	if err != nil {
		t.Fatalf("InitHost fresh: %v", err)
	}
	if freshRes.TraefikYAML == "" {
		t.Fatal("expected rendered TraefikYAML")
	}

	var cmds []string
	for _, call := range freshExec.calls {
		if call.Name != "docker" {
			t.Fatalf("InitHost must use docker CLI only, got %q", call.Name)
		}
		cmds = append(cmds, strings.Join(call.Args, " "))
	}
	wantSubstrings := []string{
		"info --format {{.Swarm.LocalNodeState}}",
		"swarm init --advertise-addr 10.0.0.10",
		"network ls --filter name=edge",
		"network create --driver overlay --attachable edge",
		"stack deploy --detach=false -c - traefik",
	}
	for i, want := range wantSubstrings {
		if i >= len(cmds) || !strings.Contains(cmds[i], want) {
			t.Fatalf("step %d = %q, want substring %q (all=%v)", i, cmds, want, cmds)
		}
	}

	// 场景 2：Swarm 已激活且 edge 网络已存在时，跳过 swarm init 与 network create，仅更新 Traefik 栈。
	activeExec := &fakeExecutor{
		handler: func(spec CmdSpec, _ string) (CmdResult, error) {
			if spec.Name == "docker" && slices.Contains(spec.Args, "info") {
				return CmdResult{Stdout: "active\n"}, nil
			}
			if spec.Name == "docker" && slices.Contains(spec.Args, "network") && slices.Contains(spec.Args, "ls") {
				return CmdResult{Stdout: "other\nedge\n"}, nil
			}
			return CmdResult{}, nil
		},
	}
	if _, err := (&Deployer{Exec: activeExec, Stdout: io.Discard, Stderr: io.Discard}).InitHost(context.Background(), cfg); err != nil {
		t.Fatalf("InitHost active: %v", err)
	}
	if len(activeExec.calls) != 3 {
		t.Fatalf("expected 3 docker calls when already initialized, got %d (%+v)", len(activeExec.calls), activeExec.calls)
	}
}

func TestDirectBuildDeployAndPruneImages(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	dockerfile := "FROM gcr.io/distroless/static-debian12:nonroot\nCOPY app /app/app\n"
	if err := os.WriteFile(filepath.Join(dir, "Dockerfile"), []byte(dockerfile), 0o600); err != nil {
		t.Fatal(err)
	}
	appYAML := `
app: demo-direct
build:
  mode: direct
  command: printf 'binary-payload' > "$SWARM_OUT/app"
services:
  web:
    command: ["serve"]
    port: 8080
hooks:
  pre_deploy:
    - container: ["migrate"]
`
	if err := os.WriteFile(filepath.Join(dir, "swarm.yaml"), []byte(strings.TrimSpace(appYAML)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	prodDir := filepath.Join(dir, "deploy", "targets", "prod")
	if err := os.MkdirAll(prodDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, "swarm.yaml"), []byte("host: ubuntu@203.0.113.10\ndomain: direct.example.com\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(prodDir, ".env"), []byte("APP_ENV=production\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(filepath.Join(dir, "swarm.yaml"), "", "prod")
	if err != nil {
		t.Fatalf("Load direct config: %v", err)
	}
	if cfg.EffectiveBuildMode() != "direct" || cfg.App.Image != "demo-direct" {
		t.Fatalf("mode=%q image=%q, want direct / demo-direct", cfg.EffectiveBuildMode(), cfg.App.Image)
	}
	if goos, goarch := cfg.ParsePlatform(); goos != "linux" || goarch != "amd64" {
		t.Fatalf("ParsePlatform = (%q, %q), want (linux, amd64)", goos, goarch)
	}

	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer healthSrv.Close()
	cfg.Target.HealthURL = healthSrv.URL + "/up"

	exec := &fakeExecutor{
		handler: func(spec CmdSpec, _ string) (CmdResult, error) {
			if spec.Name == "git" {
				return CmdResult{Stdout: "abc1234\n"}, nil
			}
			if spec.Name == "sh" {
				// 验证真实在临时 SWARM_OUT 下生成产物文件以计算稳定哈希。
				var outDir string
				for _, e := range spec.Env {
					if v, ok := strings.CutPrefix(e, "SWARM_OUT="); ok {
						outDir = v
					}
				}
				if outDir == "" {
					return CmdResult{}, errors.New("missing SWARM_OUT")
				}
				if err := os.WriteFile(filepath.Join(outDir, "app"), []byte("binary-payload"), 0o755); err != nil {
					return CmdResult{}, err
				}
				return CmdResult{}, nil
			}
			if spec.Name == "docker" && slices.Contains(spec.Args, "image") && slices.Contains(spec.Args, "inspect") {
				return CmdResult{}, errors.New("no such image")
			}
			if spec.Name == "docker" && slices.Contains(spec.Args, "secret") && slices.Contains(spec.Args, "ls") {
				return CmdResult{}, nil
			}
			if spec.Name == "docker" && slices.Contains(spec.Args, "image") && slices.Contains(spec.Args, "ls") {
				return CmdResult{
					Stdout: strings.Join([]string{
						"2026-12-08 04:00:00\tdemo-direct:sha-0000004-44444444",
						"2026-12-08 03:00:00\tdemo-direct:sha-0000003-33333333",
						"2026-12-08 02:00:00\tdemo-direct:sha-0000002-22222222",
						"2026-12-08 01:00:00\tdemo-direct:sha-0000001-11111111",
					}, "\n"),
				}, nil
			}
			return CmdResult{}, nil
		},
	}

	d := &Deployer{Exec: exec, Stdout: io.Discard, Stderr: io.Discard}
	res, err := d.Deploy(context.Background(), cfg, DeployOptions{
		HealthTimeout:  time.Second,
		HealthInterval: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("Deploy direct: %v", err)
	}
	if !strings.HasPrefix(res.Image, "demo-direct:sha-abc1234-") {
		t.Fatalf("unexpected direct image tag %q", res.Image)
	}
	if !slices.Equal(res.PrunedImages, []string{"demo-direct:sha-0000002-22222222", "demo-direct:sha-0000001-11111111"}) {
		t.Fatalf("unexpected pruned images: %v", res.PrunedImages)
	}

	var sawBuildxLoad, sawPull, sawResolveNever, sawLocalCompile bool
	for _, call := range exec.calls {
		if call.Name == "sh" && slices.Contains(call.Env, "SWARM_GOARCH=amd64") {
			sawLocalCompile = true
		}
		if call.Name == "docker" && slices.Contains(call.Args, "buildx") && slices.Contains(call.Args, "--load") && slices.Contains(call.Args, "--builder") {
			sawBuildxLoad = true
		}
		if call.Name == "docker" && slices.Contains(call.Args, "pull") {
			sawPull = true
		}
		if call.Name == "docker" && slices.Contains(call.Args, "stack") && slices.Contains(call.Args, "deploy") {
			joined := strings.Join(call.Args, " ")
			if strings.Contains(joined, "--resolve-image never") && !strings.Contains(joined, "--with-registry-auth") {
				sawResolveNever = true
			}
		}
	}
	if !sawLocalCompile || !sawBuildxLoad || sawPull || !sawResolveNever {
		t.Fatalf("flags mismatch: local=%v buildxLoad=%v pull=%v resolveNever=%v", sawLocalCompile, sawBuildxLoad, sawPull, sawResolveNever)
	}

	// 验证已有相同内容哈希镜像时跳过远端 buildx，直接复用；且显式传入远端 registry --image 时走 pull 分支。
	reuseExec := &fakeExecutor{
		handler: func(spec CmdSpec, _ string) (CmdResult, error) {
			if spec.Name == "git" {
				return CmdResult{Stdout: "abc1234\n"}, nil
			}
			if spec.Name == "sh" {
				var outDir string
				for _, e := range spec.Env {
					if v, ok := strings.CutPrefix(e, "SWARM_OUT="); ok {
						outDir = v
					}
				}
				_ = os.WriteFile(filepath.Join(outDir, "app"), []byte("binary-payload"), 0o755)
				return CmdResult{}, nil
			}
			if spec.Name == "docker" && slices.Contains(spec.Args, "image") && slices.Contains(spec.Args, "inspect") {
				return CmdResult{Stdout: "sha256:existing\n"}, nil
			}
			return CmdResult{}, nil
		},
	}
	reuseRes, err := (&Deployer{Exec: reuseExec, Stdout: io.Discard, Stderr: io.Discard}).Build(context.Background(), cfg)
	if err != nil {
		t.Fatalf("Build reuse: %v", err)
	}
	if !reuseRes.Reused {
		t.Fatalf("expected Reused=true when image already exists")
	}
	for _, call := range reuseExec.calls {
		if call.Name == "docker" && slices.Contains(call.Args, "buildx") {
			t.Fatal("must not call buildx when image already exists")
		}
	}

	if hasRegistryHost("demo-direct:sha-123") || !hasRegistryHost("ghcr.io/org/app:sha-123") || !hasRegistryHost("localhost:5000/app:latest") {
		t.Fatal("hasRegistryHost returned unexpected classification")
	}
}
