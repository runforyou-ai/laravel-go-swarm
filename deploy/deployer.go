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
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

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
	PrunedImages  []string `json:"pruned_images,omitempty"`
	HealthURL     string   `json:"health_url,omitempty"`
	DryRun        bool     `json:"dry_run,omitempty"`
	StackYAML     string   `json:"stack_yaml,omitempty"`
}

// BuildResult 返回本机交叉编译与远端封装镜像的结果。
type BuildResult struct {
	Target   string `json:"target"`
	Host     string `json:"host"`
	Image    string `json:"image"`
	Platform string `json:"platform"`
	Reused   bool   `json:"reused,omitempty"`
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

// InitHost 通过 docker -H ssh://<host> 在已安装 Docker 的目标机初始化 Swarm、Overlay 网络与 Traefik v3 边缘栈。
func (d *Deployer) InitHost(ctx context.Context, cfg *ResolvedConfig) (*InitResult, error) {
	traefikYAML, err := RenderTraefik(cfg)
	if err != nil {
		return nil, err
	}

	host := dockerHost(cfg.Target.Host)
	edgeNet := cfg.App.Edge.Network
	d.logf("==> 检查 %s 上的 Docker Swarm 状态 (%s)", cfg.Target.Host, edgeNet)

	stateRes, err := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", host, "info", "--format", "{{.Swarm.LocalNodeState}}"},
	})
	if err != nil {
		return nil, fmt.Errorf("check docker swarm state on %s: %w", cfg.Target.Host, err)
	}
	if strings.TrimSpace(stateRes.Stdout) != "active" {
		d.logf("==> 初始化 Swarm 管理节点 (%s)", cfg.Target.Host)
		initArgs := []string{"-H", host, "swarm", "init"}
		if addr := strings.TrimSpace(cfg.Target.AdvertiseAddr); addr != "" {
			initArgs = append(initArgs, "--advertise-addr", addr)
		}
		if _, err := d.exec().Run(ctx, CmdSpec{
			Name:   "docker",
			Args:   initArgs,
			Stdout: d.stdout(),
			Stderr: d.stderr(),
		}); err != nil {
			return nil, fmt.Errorf("docker swarm init on %s: %w", cfg.Target.Host, err)
		}
	}

	netRes, err := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", host, "network", "ls", "--filter", "name=" + edgeNet, "--format", "{{.Name}}"},
	})
	if err != nil {
		return nil, fmt.Errorf("list docker networks on %s: %w", cfg.Target.Host, err)
	}
	hasNet := false
	for _, line := range strings.Split(netRes.Stdout, "\n") {
		if strings.TrimSpace(line) == edgeNet {
			hasNet = true
			break
		}
	}
	if !hasNet {
		d.logf("==> 创建 Overlay 网络 %s", edgeNet)
		if _, err := d.exec().Run(ctx, CmdSpec{
			Name:   "docker",
			Args:   []string{"-H", host, "network", "create", "--driver", "overlay", "--attachable", edgeNet},
			Stdout: d.stdout(),
			Stderr: d.stderr(),
		}); err != nil {
			return nil, fmt.Errorf("create overlay network %s: %w", edgeNet, err)
		}
	}

	d.logf("==> 部署 Traefik 边缘代理 Stack (%s)", edgeNet)
	if _, err := d.exec().Run(ctx, CmdSpec{
		Name:   "docker",
		Args:   []string{"-H", host, "stack", "deploy", "--detach=false", "-c", "-", "traefik"},
		Stdin:  strings.NewReader(traefikYAML),
		Stdout: d.stdout(),
		Stderr: d.stderr(),
	}); err != nil {
		return nil, fmt.Errorf("deploy traefik stack: %w", err)
	}

	return &InitResult{
		Host:        cfg.Target.Host,
		Network:     edgeNet,
		TraefikYAML: traefikYAML,
	}, nil
}

// Build 按配置执行镜像构建：direct 模式在本机执行编译脚本后直传目标宿主机组装镜像，registry 模式在本机执行 buildx 推送至镜像仓库。
func (d *Deployer) Build(ctx context.Context, cfg *ResolvedConfig) (*BuildResult, error) {
	sha, err := d.resolveGitSHA(ctx, cfg.AppDir)
	if err != nil {
		return nil, err
	}

	platform := cfg.EffectivePlatform()
	host := dockerHost(cfg.Target.Host)
	if cfg.EffectiveBuildMode() == "direct" {
		buildCtx := cfg.App.Context
		var imageRef string
		if cmdText := strings.TrimSpace(cfg.App.Build.Command); cmdText != "" {
			outDir, err := os.MkdirTemp("", "swarm-build-*")
			if err != nil {
				return nil, fmt.Errorf("create temp build output dir: %w", err)
			}
			defer func() { _ = os.RemoveAll(outDir) }()

			d.logf("==> 本机交叉编译产物 (%s)", platform)
			if _, err := d.exec().Run(ctx, CmdSpec{
				Name:   "sh",
				Args:   []string{"-ec", cmdText},
				Dir:    cfg.AppDir,
				Env:    buildEnvSlice(cfg, outDir),
				Stdout: d.stdout(),
				Stderr: d.stderr(),
			}); err != nil {
				return nil, fmt.Errorf("build command failed: %w", err)
			}

			hash8, err := hashDirectInputs(cfg.App.Dockerfile, outDir)
			if err != nil {
				return nil, err
			}
			imageRef = fmt.Sprintf("%s:sha-%s-%s", cfg.App.Image, sha, hash8)
			buildCtx = outDir
		} else {
			imageRef = cfg.App.Image + ":sha-" + sha
		}

		if d.imageExists(ctx, host, imageRef) {
			d.logf("==> 复用目标宿主机已有镜像 %s", imageRef)
			return &BuildResult{
				Target:   cfg.TargetName,
				Host:     cfg.Target.Host,
				Image:    imageRef,
				Platform: platform,
				Reused:   true,
			}, nil
		}

		d.logf("==> 直传产物并在 %s 组装镜像 %s (%s)", cfg.Target.Host, imageRef, platform)
		if _, err := d.exec().Run(ctx, CmdSpec{
			Name: "docker",
			Args: []string{
				"-H", host,
				"buildx", "build",
				"--builder", "default",
				"--load",
				"--platform", platform,
				"-f", cfg.App.Dockerfile,
				"-t", imageRef,
				buildCtx,
			},
			Stdout: d.stdout(),
			Stderr: d.stderr(),
		}); err != nil {
			return nil, fmt.Errorf("remote docker build %s on %s: %w", imageRef, cfg.Target.Host, err)
		}

		return &BuildResult{
			Target:   cfg.TargetName,
			Host:     cfg.Target.Host,
			Image:    imageRef,
			Platform: platform,
		}, nil
	}

	imageRef := cfg.App.Image + ":sha-" + sha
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

	return &BuildResult{
		Target:   cfg.TargetName,
		Host:     cfg.Target.Host,
		Image:    imageRef,
		Platform: platform,
	}, nil
}

// Deploy 执行构建分发（除非指定 --image）、Secret 轮换、前置钩子门禁、滚动部署、后置钩子与健康检查收敛。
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
	localImage := false
	if opts.DryRun {
		if imageRef == "" {
			sha, err := d.resolveGitSHA(ctx, cfg.AppDir)
			if err != nil {
				return nil, err
			}
			imageRef = cfg.App.Image + ":sha-" + sha
		}
	} else if imageRef == "" {
		buildRes, err := d.Build(ctx, cfg)
		if err != nil {
			return nil, err
		}
		imageRef = buildRes.Image
		localImage = cfg.EffectiveBuildMode() == "direct"
	} else {
		localImage = cfg.EffectiveBuildMode() == "direct" && !hasRegistryHost(imageRef)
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

	if !localImage {
		d.logf("==> 拉取镜像 %s", imageRef)
		if _, err := d.exec().Run(ctx, CmdSpec{
			Name:   "docker",
			Args:   []string{"-H", host, "pull", imageRef},
			Stdout: d.stdout(),
			Stderr: d.stderr(),
		}); err != nil {
			return nil, fmt.Errorf("pull image %s: %w", imageRef, err)
		}
	}

	if !opts.SkipHooks && len(cfg.App.Hooks.PreDeploy) > 0 {
		d.logf("==> 执行前置钩子 (pre_deploy)")
		if err := d.runSteps(ctx, cfg, cfg.App.Hooks.PreDeploy, imageRef, nil); err != nil {
			return nil, fmt.Errorf("pre_deploy hook failed: %w", err)
		}
	}

	d.logf("==> 滚动部署 Stack %s", cfg.Target.Stack)
	stackArgs := []string{"-H", host, "stack", "deploy"}
	if localImage {
		stackArgs = append(stackArgs, "--resolve-image", "never")
	} else {
		stackArgs = append(stackArgs, "--with-registry-auth", "--resolve-image", "always")
	}
	stackArgs = append(stackArgs, "--detach=false", "-c", "-", cfg.Target.Stack)
	if _, err := d.exec().Run(ctx, CmdSpec{
		Name:   "docker",
		Args:   stackArgs,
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
	if localImage {
		prunedImages, err := d.pruneImages(ctx, host, cfg.App.Image, imageRef, cfg.App.Build.KeepImages)
		if err == nil {
			result.PrunedImages = prunedImages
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

func (d *Deployer) resolveGitSHA(ctx context.Context, appDir string) (string, error) {
	shaRes, err := d.exec().Run(ctx, CmdSpec{
		Name: "git",
		Args: []string{"-C", appDir, "rev-parse", "--short", "HEAD"},
	})
	if err != nil {
		return "", fmt.Errorf("resolve git sha: %w", err)
	}
	sha := strings.TrimSpace(shaRes.Stdout)
	if sha == "" {
		return "", errors.New("resolve git sha: empty output")
	}
	return sha, nil
}

func (d *Deployer) imageExists(ctx context.Context, host, imageRef string) bool {
	res, err := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", host, "image", "inspect", "--format", "{{.Id}}", imageRef},
	})
	return err == nil && strings.TrimSpace(res.Stdout) != ""
}

func (d *Deployer) pruneImages(ctx context.Context, host, imageRepo, activeImage string, keep int) ([]string, error) {
	if keep <= 0 {
		keep = 1
	}
	res, err := d.exec().Run(ctx, CmdSpec{
		Name: "docker",
		Args: []string{"-H", host, "image", "ls", "--filter", "reference=" + imageRepo + ":sha-*", "--format", "{{.CreatedAt}}\t{{.Repository}}:{{.Tag}}"},
	})
	if err != nil {
		return nil, err
	}

	type imageEntry struct {
		createdAt string
		ref       string
	}
	var entries []imageEntry
	seen := map[string]bool{}
	for _, line := range strings.Split(res.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		created, ref, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		ref = strings.TrimSpace(ref)
		if ref == "" || strings.Contains(ref, "<none>") || ref == activeImage || seen[ref] {
			continue
		}
		seen[ref] = true
		entries = append(entries, imageEntry{createdAt: created, ref: ref})
	}
	sort.Slice(entries, func(i, j int) bool {
		return entries[i].createdAt > entries[j].createdAt
	})

	// activeImage 已占 1 个槽位，因此历史镜像仅保留 keep-1 个。
	historicalKeep := keep - 1
	if len(entries) <= historicalKeep {
		return nil, nil
	}

	var removed []string
	for _, item := range entries[historicalKeep:] {
		if _, err := d.exec().Run(ctx, CmdSpec{
			Name: "docker",
			Args: []string{"-H", host, "image", "rm", item.ref},
		}); err == nil {
			removed = append(removed, item.ref)
		}
	}
	return removed, nil
}

func hashDirectInputs(dockerfilePath, outDir string) (string, error) {
	h := sha256.New()
	dfBytes, err := os.ReadFile(dockerfilePath)
	if err != nil {
		return "", fmt.Errorf("read Dockerfile %s: %w", dockerfilePath, err)
	}
	_, _ = io.WriteString(h, "Dockerfile\x00")
	_, _ = h.Write(dfBytes)

	var relPaths []string
	if err := filepath.WalkDir(outDir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(outDir, p)
		if err != nil {
			return err
		}
		relPaths = append(relPaths, filepath.ToSlash(rel))
		return nil
	}); err != nil {
		return "", fmt.Errorf("walk build output dir %s: %w", outDir, err)
	}
	slices.Sort(relPaths)

	for _, rel := range relPaths {
		fullPath := filepath.Join(outDir, filepath.FromSlash(rel))
		data, err := os.ReadFile(fullPath)
		if err != nil {
			return "", fmt.Errorf("read build artifact %s: %w", rel, err)
		}
		_, _ = io.WriteString(h, "\x00"+rel+"\x00")
		_, _ = h.Write(data)
	}
	sum := h.Sum(nil)
	return hex.EncodeToString(sum[:4]), nil
}

func buildEnvSlice(cfg *ResolvedConfig, outDir string) []string {
	goos, goarch := cfg.ParsePlatform()
	return []string{
		"SWARM_APP=" + cfg.App.App,
		"SWARM_TARGET=" + cfg.TargetName,
		"SWARM_STACK=" + cfg.Target.Stack,
		"SWARM_DOMAIN=" + cfg.Target.Domain,
		"SWARM_PLATFORM=" + cfg.EffectivePlatform(),
		"SWARM_GOOS=" + goos,
		"SWARM_GOARCH=" + goarch,
		"SWARM_OUT=" + outDir,
	}
}

func hasRegistryHost(imageRef string) bool {
	first, _, hasSlash := strings.Cut(imageRef, "/")
	if !hasSlash {
		return false
	}
	return first == "localhost" || strings.ContainsAny(first, ".:")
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
