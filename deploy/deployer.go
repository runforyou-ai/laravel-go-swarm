package deploy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

const initHostScript = `set -euo pipefail
edge_net="$1"
skip_install="$2"
advertise_addr="${3:-}"

if ! command -v docker >/dev/null 2>&1; then
  if [[ "$skip_install" == "true" ]]; then
    echo "docker is not installed on target host" >&2
    exit 1
  fi
  curl -fsSL https://get.docker.com | sudo sh
fi

if [[ "$(id -u)" -ne 0 ]] && getent group docker >/dev/null 2>&1; then
  sudo usermod -aG docker "$USER" || true
fi

DOCKER="docker"
if ! docker info >/dev/null 2>&1; then
  DOCKER="sudo docker"
fi

if [[ "$($DOCKER info --format '{{.Swarm.LocalNodeState}}')" != "active" ]]; then
  if [[ -n "$advertise_addr" ]]; then
    $DOCKER swarm init --advertise-addr "$advertise_addr"
  elif ! $DOCKER swarm init; then
    fallback_ip="$(hostname -I | awk '{print $1}')"
    if [[ -z "$fallback_ip" ]]; then
      echo "failed to determine --advertise-addr for swarm init" >&2
      exit 1
    fi
    $DOCKER swarm init --advertise-addr "$fallback_ip"
  fi
fi

if ! $DOCKER network inspect "$edge_net" >/dev/null 2>&1; then
  $DOCKER network create --driver overlay --attachable "$edge_net"
fi
`

// Deployer 通过 docker -H ssh://<host> 与 Swarm 管理节点交互完成构建、推送、Secret 轮换、迁移与滚动发布。
type Deployer struct {
	Exec       Executor
	HTTPClient *http.Client
	Stdout     io.Writer
	Stderr     io.Writer
}

// NewDeployer 返回默认使用 OSExecutor 的 Deployer。
func NewDeployer() *Deployer {
	return &Deployer{
		Exec:       OSExecutor{},
		HTTPClient: &http.Client{Timeout: 5 * time.Second},
		Stdout:     os.Stdout,
		Stderr:     os.Stderr,
	}
}

// InitOptions 控制主机初始化行为。
type InitOptions struct {
	SkipDockerInstall bool
	SkipTraefik       bool
	TraefikOnly       bool
}

// InitResult 返回主机初始化与 Traefik 边缘栈结果。
type InitResult struct {
	Host        string `json:"host"`
	Network     string `json:"network"`
	TraefikYAML string `json:"traefik_yaml,omitempty"`
}

// DeployOptions 控制单次部署行为。
type DeployOptions struct {
	Image          string
	SkipHooks      bool
	SkipHealth     bool
	DryRun         bool
	HealthTimeout  time.Duration
	HealthInterval time.Duration
}

// DeployResult 返回部署产物与收敛摘要。
type DeployResult struct {
	Stack         string   `json:"stack"`
	Target        string   `json:"target"`
	Image         string   `json:"image"`
	SecretName    string   `json:"secret_name,omitempty"`
	PrunedSecrets []string `json:"pruned_secrets,omitempty"`
	HealthURL     string   `json:"health_url,omitempty"`
	DryRun        bool     `json:"dry_run,omitempty"`
	StackYAML     string   `json:"stack_yaml,omitempty"`
}

// ServiceStatus 对应 docker stack services 的 JSON 输出行。
type ServiceStatus struct {
	ID       string `json:"ID"`
	Name     string `json:"Name"`
	Mode     string `json:"Mode"`
	Replicas string `json:"Replicas"`
	Image    string `json:"Image"`
	Ports    string `json:"Ports"`
}

// TaskStatus 对应 docker stack ps 的 JSON 输出行。
type TaskStatus struct {
	ID           string `json:"ID"`
	Name         string `json:"Name"`
	Image        string `json:"Image"`
	Node         string `json:"Node"`
	DesiredState string `json:"DesiredState"`
	CurrentState string `json:"CurrentState"`
	Error        string `json:"Error"`
}

// StatusResult 汇总目标 Stack 的服务与任务状态。
type StatusResult struct {
	Stack    string          `json:"stack"`
	Target   string          `json:"target"`
	Services []ServiceStatus `json:"services"`
	Tasks    []TaskStatus    `json:"tasks"`
}

// RollbackResult 记录本次回滚的 Swarm 服务列表。
type RollbackResult struct {
	Stack    string   `json:"stack"`
	Target   string   `json:"target"`
	Services []string `json:"services"`
}

// RunTaskOptions 控制 Envoy 风格远程/本地任务的执行选项。
type RunTaskOptions struct {
	Image string
	Args  []string
}

// RunTaskResult 记录已执行任务或 Story 的步骤结果。
type RunTaskResult struct {
	Name   string   `json:"name"`
	Target string   `json:"target"`
	Kind   string   `json:"kind"`
	Image  string   `json:"image,omitempty"`
	Steps  []string `json:"steps"`
}

// InitHost 在目标机初始化 Docker Swarm、创建 Overlay 网络并部署嵌入式 Traefik v3 边缘代理。
func (d *Deployer) InitHost(ctx context.Context, cfg *ResolvedConfig, opts InitOptions) (*InitResult, error) {
	if opts.SkipTraefik && opts.TraefikOnly {
		return nil, errors.New("init options: skip-traefik and traefik-only cannot both be enabled")
	}

	var traefikYAML string
	if !opts.SkipTraefik {
		var err error
		traefikYAML, err = RenderTraefik(cfg)
		if err != nil {
			return nil, err
		}
	}

	if !opts.TraefikOnly {
		d.logf("==> 初始化 %s 上的 Docker Swarm 与 Overlay 网络 (%s)", cfg.Target.Host, cfg.App.Edge.Network)
		skipFlag := strconv.FormatBool(opts.SkipDockerInstall)
		if _, err := d.exec().Run(ctx, CmdSpec{
			Name:   "ssh",
			Args:   []string{cfg.Target.Host, "bash", "-s", "--", cfg.App.Edge.Network, skipFlag, strings.TrimSpace(cfg.Target.AdvertiseAddr)},
			Stdin:  strings.NewReader(initHostScript),
			Stdout: d.stdout(),
			Stderr: d.stderr(),
		}); err != nil {
			return nil, fmt.Errorf("init host %s: %w", cfg.Target.Host, err)
		}
	}

	if !opts.SkipTraefik {
		d.logf("==> 部署 Traefik 边缘代理 Stack (%s)", cfg.App.Edge.Network)
		if _, err := d.exec().Run(ctx, CmdSpec{
			Name:   "docker",
			Args:   []string{"-H", dockerHost(cfg.Target.Host), "stack", "deploy", "--detach=false", "-c", "-", "traefik"},
			Stdin:  strings.NewReader(traefikYAML),
			Stdout: d.stdout(),
			Stderr: d.stderr(),
		}); err != nil {
			return nil, fmt.Errorf("deploy traefik stack: %w", err)
		}
	}

	return &InitResult{
		Host:        cfg.Target.Host,
		Network:     cfg.App.Edge.Network,
		TraefikYAML: traefikYAML,
	}, nil
}

// Deploy 执行构建推送（除非指定 --image）、Secret 轮换、前置钩子门禁、滚动部署、后置钩子与健康检查收敛。
func (d *Deployer) Deploy(ctx context.Context, cfg *ResolvedConfig, opts DeployOptions) (*DeployResult, error) {
	var envBytes []byte
	var secretName string
	if cfg.Target.EnvFile != "" {
		raw, err := os.ReadFile(cfg.Target.EnvFile)
		if err != nil {
			return nil, fmt.Errorf("read target env_file %s: %w", cfg.Target.EnvFile, err)
		}
		envBytes = raw
		sum := sha256.Sum256(raw)
		secretName = fmt.Sprintf("%s_env_%s", cfg.Target.Stack, hex.EncodeToString(sum[:4]))
	}

	imageRef := strings.TrimSpace(opts.Image)
	if imageRef == "" {
		shaRes, err := d.exec().Run(ctx, CmdSpec{
			Name: "git",
			Args: []string{"-C", cfg.AppDir, "rev-parse", "--short", "HEAD"},
		})
		if err != nil {
			return nil, fmt.Errorf("resolve git sha: %w", err)
		}
		sha := strings.TrimSpace(shaRes.Stdout)
		if sha == "" {
			return nil, errors.New("resolve git sha: empty output")
		}
		imageRef = cfg.App.Image + ":sha-" + sha

		platform := cfg.EffectivePlatform()
		if !opts.DryRun {
			d.logf("==> 构建并推送镜像 %s (%s)", imageRef, platform)
			if _, err := d.exec().Run(ctx, CmdSpec{
				Name: "docker",
				Args: []string{
					"buildx", "build",
					"--platform", platform,
					"--push",
					"-f", cfg.App.Dockerfile,
					"-t", imageRef,
					cfg.App.Context,
				},
				Stdout: d.stdout(),
				Stderr: d.stderr(),
			}); err != nil {
				return nil, fmt.Errorf("build and push %s: %w", imageRef, err)
			}
		}
	}

	stackYAML, err := RenderStack(cfg, imageRef, secretName)
	if err != nil {
		return nil, err
	}

	result := &DeployResult{
		Stack:      cfg.Target.Stack,
		Target:     cfg.TargetName,
		Image:      imageRef,
		SecretName: secretName,
		HealthURL:  cfg.EffectiveHealthURL(),
		DryRun:     opts.DryRun,
		StackYAML:  stackYAML,
	}
	if opts.DryRun {
		return result, nil
	}

	host := dockerHost(cfg.Target.Host)
	if secretName != "" {
		d.logf("==> 同步 Swarm Secret (%s)", secretName)
		if err := d.ensureSecret(ctx, host, secretName, envBytes); err != nil {
			return nil, err
		}
	}

	d.logf("==> 拉取镜像 %s", imageRef)
	if _, err := d.exec().Run(ctx, CmdSpec{
		Name:   "docker",
		Args:   []string{"-H", host, "pull", imageRef},
		Stdout: d.stdout(),
		Stderr: d.stderr(),
	}); err != nil {
		return nil, fmt.Errorf("pull image %s: %w", imageRef, err)
	}

	if !opts.SkipHooks && len(cfg.App.Hooks.PreDeploy) > 0 {
		d.logf("==> 执行前置钩子 (pre_deploy)")
		if err := d.runSteps(ctx, cfg, cfg.App.Hooks.PreDeploy, imageRef, nil); err != nil {
			return nil, fmt.Errorf("pre_deploy hook failed: %w", err)
		}
	}

	d.logf("==> 滚动部署 Stack %s", cfg.Target.Stack)
	if _, err := d.exec().Run(ctx, CmdSpec{
		Name:   "docker",
		Args:   []string{"-H", host, "stack", "deploy", "--with-registry-auth", "--resolve-image", "always", "--detach=false", "-c", "-", cfg.Target.Stack},
		Stdin:  strings.NewReader(stackYAML),
		Stdout: d.stdout(),
		Stderr: d.stderr(),
	}); err != nil {
		return nil, fmt.Errorf("deploy stack %s: %w", cfg.Target.Stack, err)
	}

	if secretName != "" {
		pruned, err := d.pruneSecrets(ctx, host, cfg.Target.Stack, secretName, cfg.App.KeepSecrets)
		if err == nil {
			result.PrunedSecrets = pruned
		}
	}

	if !opts.SkipHooks && len(cfg.App.Hooks.PostDeploy) > 0 {
		d.logf("==> 执行后置钩子 (post_deploy)")
		if err := d.runSteps(ctx, cfg, cfg.App.Hooks.PostDeploy, imageRef, nil); err != nil {
			return nil, fmt.Errorf("post_deploy hook failed: %w", err)
		}
	}

	if !opts.SkipHealth && result.HealthURL != "" {
		d.logf("==> 检查公网健康探针 %s", result.HealthURL)
		timeout := opts.HealthTimeout
		if timeout <= 0 {
			timeout = 40 * time.Second
		}
		interval := opts.HealthInterval
		if interval <= 0 {
			interval = 2 * time.Second
		}
		if err := d.waitForHealth(ctx, host, cfg.Target.Stack, result.HealthURL, timeout, interval); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// Status 查询目标 Stack 的服务副本状态与任务分布。
func (d *Deployer) Status(ctx context.Context, cfg *ResolvedConfig) (*StatusResult, error) {
	host := dockerHost(cfg.Target.Host)
	svcRes, err := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", host, "stack", "services", cfg.Target.Stack, "--format", "{{json .}}"},
	})
	if err != nil {
		return nil, fmt.Errorf("query stack services: %w", err)
	}
	psRes, err := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", host, "stack", "ps", cfg.Target.Stack, "--format", "{{json .}}"},
	})
	if err != nil {
		return nil, fmt.Errorf("query stack ps: %w", err)
	}

	services, err := parseJSONLines[ServiceStatus](svcRes.Stdout)
	if err != nil {
		return nil, fmt.Errorf("parse stack services: %w", err)
	}
	tasks, err := parseJSONLines[TaskStatus](psRes.Stdout)
	if err != nil {
		return nil, fmt.Errorf("parse stack tasks: %w", err)
	}

	return &StatusResult{
		Stack:    cfg.Target.Stack,
		Target:   cfg.TargetName,
		Services: services,
		Tasks:    tasks,
	}, nil
}

// Logs 输出或持续追踪目标服务的 Docker Swarm 日志。
func (d *Deployer) Logs(ctx context.Context, cfg *ResolvedConfig, service string, tail int, follow bool) error {
	svcName, err := resolveServiceName(cfg, service)
	if err != nil {
		return err
	}
	if tail <= 0 {
		tail = 100
	}

	args := []string{"-H", dockerHost(cfg.Target.Host), "service", "logs"}
	if follow {
		args = append(args, "--follow")
	}
	args = append(args, "--tail", strconv.Itoa(tail), cfg.Target.Stack+"_"+svcName)

	_, err = d.exec().Run(ctx, CmdSpec{
		Name:   "docker",
		Args:   args,
		Stdout: d.stdout(),
		Stderr: d.stderr(),
	})
	return err
}

// Rollback 回滚指定服务或整个 Stack 中的全部服务，并等待 Swarm 收敛。
func (d *Deployer) Rollback(ctx context.Context, cfg *ResolvedConfig, service string) (*RollbackResult, error) {
	var targets []string
	if strings.TrimSpace(service) != "" {
		svcName, err := resolveServiceName(cfg, service)
		if err != nil {
			return nil, err
		}
		targets = []string{svcName}
	} else {
		targets = cfg.OrderedServiceNames()
	}

	host := dockerHost(cfg.Target.Host)
	rolled := make([]string, 0, len(targets))
	for _, svcName := range targets {
		fullName := cfg.Target.Stack + "_" + svcName
		d.logf("==> 回滚服务 %s", fullName)
		if _, err := d.exec().Run(ctx, CmdSpec{
			Name:   "docker",
			Args:   []string{"-H", host, "service", "rollback", "--detach=false", fullName},
			Stdout: d.stdout(),
			Stderr: d.stderr(),
		}); err != nil {
			return nil, fmt.Errorf("rollback %s: %w", fullName, err)
		}
		rolled = append(rolled, fullName)
	}

	return &RollbackResult{
		Stack:    cfg.Target.Stack,
		Target:   cfg.TargetName,
		Services: rolled,
	}, nil
}

// RunTask 按 Envoy 风格执行 swarm.yaml 中定义的 story（任务编排）或单个 task。
func (d *Deployer) RunTask(ctx context.Context, cfg *ResolvedConfig, name string, opts RunTaskOptions) (*RunTaskResult, error) {
	var steps []StepConfig
	var labels []string
	kind := "task"

	if storyTasks, ok := cfg.App.Stories[name]; ok {
		kind = "story"
		for _, taskName := range storyTasks {
			task, exists := cfg.App.Tasks[taskName]
			if !exists {
				return nil, fmt.Errorf("story %q references unknown task %q", name, taskName)
			}
			steps = append(steps, task.AsStep())
			labels = append(labels, taskName)
		}
	} else if task, ok := cfg.App.Tasks[name]; ok {
		step := task.AsStep()
		if len(step.Container) > 0 && len(opts.Args) > 0 {
			step.Container = append(slices.Clone(step.Container), opts.Args...)
		}
		steps = []StepConfig{step}
		labels = []string{name}
	} else {
		return nil, fmt.Errorf("task or story %q is not defined", name)
	}

	imageRef := strings.TrimSpace(opts.Image)
	needsImage := false
	for _, step := range steps {
		if len(step.Container) > 0 {
			needsImage = true
			break
		}
	}
	if needsImage && imageRef == "" {
		discovered, err := d.inspectLiveImage(ctx, cfg)
		if err != nil {
			return nil, err
		}
		imageRef = discovered
	}

	if err := d.runSteps(ctx, cfg, steps, imageRef, labels); err != nil {
		return nil, err
	}

	return &RunTaskResult{
		Name:   name,
		Target: cfg.TargetName,
		Kind:   kind,
		Image:  imageRef,
		Steps:  labels,
	}, nil
}

func (d *Deployer) inspectLiveImage(ctx context.Context, cfg *ResolvedConfig) (string, error) {
	svcName, err := resolveServiceName(cfg, "")
	if err != nil {
		return "", err
	}
	fullName := cfg.Target.Stack + "_" + svcName
	res, err := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", dockerHost(cfg.Target.Host), "service", "inspect", "--format", "{{.Spec.TaskTemplate.ContainerSpec.Image}}", fullName},
	})
	if err != nil {
		return "", fmt.Errorf("inspect live image for %s (pass --image explicitly): %w", fullName, err)
	}
	imageRef := strings.TrimSpace(res.Stdout)
	if imageRef == "" {
		return "", fmt.Errorf("empty live image on service %s (pass --image explicitly)", fullName)
	}
	return imageRef, nil
}

func (d *Deployer) ensureSecret(ctx context.Context, host, secretName string, content []byte) error {
	res, err := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", host, "secret", "ls", "--filter", "name=" + secretName, "--format", "{{.Name}}"},
	})
	if err != nil {
		return fmt.Errorf("list docker secrets: %w", err)
	}
	for _, line := range strings.Split(res.Stdout, "\n") {
		if strings.TrimSpace(line) == secretName {
			return nil
		}
	}

	if _, err := d.exec().Run(ctx, CmdSpec{
		Name:  "docker",
		Args:  []string{"-H", host, "secret", "create", secretName, "-"},
		Stdin: bytes.NewReader(content),
	}); err != nil {
		return fmt.Errorf("create secret %s: %w", secretName, err)
	}
	return nil
}

func (d *Deployer) pruneSecrets(ctx context.Context, host, stack, activeSecret string, keep int) ([]string, error) {
	if keep <= 0 {
		keep = 1
	}
	prefix := stack + "_env_"
	res, err := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", host, "secret", "ls", "--filter", "name=" + prefix, "--format", "{{.CreatedAt}}\t{{.Name}}"},
	})
	if err != nil {
		return nil, err
	}

	type secretEntry struct {
		createdAt string
		name      string
	}
	var entries []secretEntry
	for _, line := range strings.Split(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		created, name, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		name = strings.TrimSpace(name)
		if !strings.HasPrefix(name, prefix) || name == activeSecret {
			continue
		}
		entries = append(entries, secretEntry{createdAt: created, name: name})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].createdAt > entries[j].createdAt
	})

	// activeSecret 已占 1 个槽位，因此历史秘密仅保留 keep-1 个。
	historicalKeep := keep - 1
	if len(entries) <= historicalKeep {
		return nil, nil
	}

	var removed []string
	for _, item := range entries[historicalKeep:] {
		if _, err := d.exec().Run(ctx, CmdSpec{
			Name: "docker",
			Args: []string{"-H", host, "secret", "rm", item.name},
		}); err == nil {
			removed = append(removed, item.name)
		}
	}
	return removed, nil
}

func (d *Deployer) runSteps(ctx context.Context, cfg *ResolvedConfig, steps []StepConfig, imageRef string, stepNames []string) error {
	host := dockerHost(cfg.Target.Host)
	var normalizedEnvPath string
	var cleanupEnv func()

	for i, step := range steps {
		if i < len(stepNames) && stepNames[i] != "" {
			d.logf("--> 执行任务: %s", stepNames[i])
		}
		switch {
		case len(step.Container) > 0:
			netName := strings.TrimSpace(step.Network)
			if netName == "" {
				netName = cfg.Target.PreDeployNetwork
			}
			args := []string{"-H", host, "run", "--rm"}
			if netName != "" {
				args = append(args, "--network", netName)
			}
			if cfg.Target.EnvFile != "" {
				if normalizedEnvPath == "" {
					p, cleanup, err := normalizeEnvFile(cfg.Target.EnvFile)
					if err != nil {
						return err
					}
					normalizedEnvPath = p
					cleanupEnv = cleanup
					defer cleanupEnv()
				}
				args = append(args, "--env-file", normalizedEnvPath)
			}
			for _, k := range slices.Sorted(mapsKeys(cfg.Target.Env)) {
				args = append(args, "-e", k+"="+cfg.Target.Env[k])
			}
			args = append(args, imageRef)
			args = append(args, step.Container...)

			if _, err := d.exec().Run(ctx, CmdSpec{
				Name:   "docker",
				Args:   args,
				Stdout: d.stdout(),
				Stderr: d.stderr(),
			}); err != nil {
				return err
			}

		case strings.TrimSpace(step.Shell) != "":
			envExport := shellEnvExports(cfg, imageRef)
			if _, err := d.exec().Run(ctx, CmdSpec{
				Name:   "ssh",
				Args:   []string{cfg.Target.Host, "bash", "-se"},
				Stdin:  strings.NewReader(envExport + step.Shell + "\n"),
				Stdout: d.stdout(),
				Stderr: d.stderr(),
			}); err != nil {
				return err
			}

		case strings.TrimSpace(step.Local) != "":
			if _, err := d.exec().Run(ctx, CmdSpec{
				Name:   "sh",
				Args:   []string{"-ec", step.Local},
				Dir:    cfg.AppDir,
				Env:    processEnvSlice(cfg, imageRef),
				Stdout: d.stdout(),
				Stderr: d.stderr(),
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

func (d *Deployer) waitForHealth(ctx context.Context, host, stack, healthURL string, timeout, interval time.Duration) error {
	deadline := time.Now().Add(timeout)
	client := d.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}

	var lastErr error
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthURL, nil)
		if err != nil {
			return fmt.Errorf("build health request %s: %w", healthURL, err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			lastErr = fmt.Errorf("status %d", resp.StatusCode)
		} else {
			lastErr = err
		}

		if time.Now().After(deadline) {
			break
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(interval):
		}
	}

	psRes, _ := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", host, "stack", "ps", stack, "--no-trunc"},
	})
	detail := strings.TrimSpace(psRes.Stdout)
	if detail != "" {
		return fmt.Errorf("healthcheck %s did not return 200 (%v)\n%s", healthURL, lastErr, detail)
	}
	return fmt.Errorf("healthcheck %s did not return 200 (%v)", healthURL, lastErr)
}

func (d *Deployer) exec() Executor {
	if d.Exec != nil {
		return d.Exec
	}
	return OSExecutor{}
}

func (d *Deployer) stdout() io.Writer {
	if d.Stdout != nil {
		return d.Stdout
	}
	return os.Stdout
}

func (d *Deployer) stderr() io.Writer {
	if d.Stderr != nil {
		return d.Stderr
	}
	return os.Stderr
}

func (d *Deployer) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(d.stderr(), format+"\n", args...)
}

func dockerHost(targetHost string) string {
	trimmed := strings.TrimSpace(targetHost)
	if strings.Contains(trimmed, "://") {
		return trimmed
	}
	return "ssh://" + trimmed
}

func resolveServiceName(cfg *ResolvedConfig, requested string) (string, error) {
	name := strings.TrimSpace(requested)
	if name == "" {
		if _, ok := cfg.App.Services["web"]; ok {
			return "web", nil
		}
		ordered := cfg.OrderedServiceNames()
		if len(ordered) == 0 {
			return "", errors.New("no services configured")
		}
		return ordered[0], nil
	}
	if _, ok := cfg.App.Services[name]; !ok {
		return "", fmt.Errorf("service %q is not defined in swarm.yaml", name)
	}
	return name, nil
}

func parseJSONLines[T any](raw string) ([]T, error) {
	var out []T
	for _, line := range strings.Split(raw, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var item T
		if err := json.Unmarshal([]byte(trimmed), &item); err != nil {
			return nil, err
		}
		out = append(out, item)
	}
	return out, nil
}

func shellEnvExports(cfg *ResolvedConfig, imageRef string) string {
	var b strings.Builder
	pairs := [][2]string{
		{"SWARM_APP", cfg.App.App},
		{"SWARM_TARGET", cfg.TargetName},
		{"SWARM_STACK", cfg.Target.Stack},
		{"SWARM_IMAGE", imageRef},
		{"SWARM_DOMAIN", cfg.Target.Domain},
	}
	for _, p := range pairs {
		b.WriteString("export ")
		b.WriteString(p[0])
		b.WriteByte('=')
		b.WriteString(shellQuote(p[1]))
		b.WriteByte('\n')
	}
	return b.String()
}

func processEnvSlice(cfg *ResolvedConfig, imageRef string) []string {
	return []string{
		"SWARM_APP=" + cfg.App.App,
		"SWARM_TARGET=" + cfg.TargetName,
		"SWARM_STACK=" + cfg.Target.Stack,
		"SWARM_IMAGE=" + imageRef,
		"SWARM_DOMAIN=" + cfg.Target.Domain,
	}
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}

func mapsKeys[M ~map[string]V, V any](m M) func(func(string) bool) {
	return func(yield func(string) bool) {
		for k := range m {
			if !yield(k) {
				return
			}
		}
	}
}
