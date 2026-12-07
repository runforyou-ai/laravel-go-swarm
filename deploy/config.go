package deploy

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	// DefaultPlatform 是未显式配置时的镜像构建目标平台。
	DefaultPlatform = "linux/amd64"
	// DefaultDockerfile 是默认的 Dockerfile 相对路径。
	DefaultDockerfile = "Dockerfile"
	// DefaultTargetsDir 是默认的多环境目标配置目录。
	DefaultTargetsDir = "deploy/targets"
	// DefaultKeepSecrets 是默认保留的历史 Swarm Secret 数量。
	DefaultKeepSecrets = 3
	// DefaultKeepImages 是 direct 模式下目标宿主机默认保留的历史镜像数量。
	DefaultKeepImages = 3
	// DefaultSecretTarget 是容器内挂载应用环境文件的默认路径。
	DefaultSecretTarget = "/app/.env"
	// DefaultSecretUID 是 Distroless nonroot 用户 UID。
	DefaultSecretUID = "65532"
	// DefaultSecretGID 是 Distroless nonroot 用户 GID。
	DefaultSecretGID = "65532"
)

// Duration 支持在 YAML 中写 "120s" / "2m" 字符串或整数秒数。
type Duration time.Duration

// UnmarshalYAML 将 Duration 字符串或整数秒解析为 Duration。
func (d *Duration) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind != yaml.ScalarNode {
		return fmt.Errorf("duration must be a scalar, got %v", value.Kind)
	}
	raw := strings.TrimSpace(value.Value)
	if raw == "" {
		*d = 0
		return nil
	}
	if secs, err := strconv.Atoi(raw); err == nil {
		*d = Duration(time.Duration(secs) * time.Second)
		return nil
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

// MarshalYAML 以 Go Duration 字符串形式序列化非零时长。
func (d Duration) MarshalYAML() (any, error) {
	return time.Duration(d).String(), nil
}

// DurationValue 返回底层 time.Duration。
func (d Duration) DurationValue() time.Duration {
	return time.Duration(d)
}

// BuildConfig 描述镜像构建与分发模式：支持本机编译产物直传目标宿主机打包（direct）或推送至镜像仓库（registry）。
type BuildConfig struct {
	Mode       string `yaml:"mode,omitempty"`
	Command    string `yaml:"command,omitempty"`
	KeepImages int    `yaml:"keep_images,omitempty"`
}

// AppConfig 描述项目根目录 swarm.yaml 中的声明式 Swarm 应用架构与自定义任务。
type AppConfig struct {
	App         string                   `yaml:"app"`
	Image       string                   `yaml:"image"`
	Build       BuildConfig              `yaml:"build,omitempty"`
	Platform    string                   `yaml:"platform,omitempty"`
	Dockerfile  string                   `yaml:"dockerfile,omitempty"`
	Context     string                   `yaml:"context,omitempty"`
	TargetsDir  string                   `yaml:"targets_dir,omitempty"`
	KeepSecrets int                      `yaml:"keep_secrets,omitempty"`
	Edge        EdgeConfig               `yaml:"edge,omitempty"`
	Services    map[string]ServiceConfig `yaml:"services"`
	Hooks       HooksConfig              `yaml:"hooks,omitempty"`
	Tasks       map[string]TaskConfig    `yaml:"tasks,omitempty"`
	Stories     map[string][]string      `yaml:"stories,omitempty"`
	Targets     map[string]TargetConfig  `yaml:"targets,omitempty"`
}

// EdgeConfig 描述全局 Traefik v3 边缘反代与 Overlay 网络参数。
type EdgeConfig struct {
	Image          string   `yaml:"image,omitempty"`
	Network        string   `yaml:"network,omitempty"`
	CertResolver   string   `yaml:"cert_resolver,omitempty"`
	RefreshSeconds Duration `yaml:"refresh_seconds,omitempty"`
	ReadTimeout    Duration `yaml:"read_timeout,omitempty"`
	WriteTimeout   Duration `yaml:"write_timeout,omitempty"`
	IdleTimeout    Duration `yaml:"idle_timeout,omitempty"`
}

// ServiceConfig 描述一个 Swarm 服务及其优雅停机、健康检查与路由规则。
type ServiceConfig struct {
	Command         []string          `yaml:"command,omitempty"`
	Port            int               `yaml:"port,omitempty"`
	Public          *bool             `yaml:"public,omitempty"`
	Streaming       bool              `yaml:"streaming,omitempty"`
	Singleton       bool              `yaml:"singleton,omitempty"`
	Replicas        *int              `yaml:"replicas,omitempty"`
	Healthcheck     HealthcheckConfig `yaml:"healthcheck,omitempty"`
	ShutdownTimeout Duration          `yaml:"shutdown_timeout,omitempty"`
	DrainDelay      Duration          `yaml:"drain_delay,omitempty"`
	StopGracePeriod Duration          `yaml:"stop_grace_period,omitempty"`
	UpdateOrder     string            `yaml:"update_order,omitempty"`
	Monitor         Duration          `yaml:"monitor,omitempty"`
	Env             map[string]string `yaml:"env,omitempty"`
	Volumes         []string          `yaml:"volumes,omitempty"`
	Networks        []string          `yaml:"networks,omitempty"`
	ExtraHosts      []string          `yaml:"extra_hosts,omitempty"`
	Labels          map[string]string `yaml:"labels,omitempty"`
	SecretTarget    string            `yaml:"secret_target,omitempty"`
	SecretUID       string            `yaml:"secret_uid,omitempty"`
	SecretGID       string            `yaml:"secret_gid,omitempty"`
}

// IsPublic 返回服务是否需要挂载至边缘网络并暴露 HTTPS 路由。
func (s ServiceConfig) IsPublic() bool {
	if s.Public != nil {
		return *s.Public
	}
	return s.Port > 0
}

// HealthcheckConfig 配置容器探针命令与周期。
type HealthcheckConfig struct {
	Disabled    bool     `yaml:"disabled,omitempty"`
	Command     []string `yaml:"command,omitempty"`
	Interval    Duration `yaml:"interval,omitempty"`
	Timeout     Duration `yaml:"timeout,omitempty"`
	Retries     int      `yaml:"retries,omitempty"`
	StartPeriod Duration `yaml:"start_period,omitempty"`
}

// HooksConfig 定义发布生命周期钩子步骤。
type HooksConfig struct {
	PreDeploy  []StepConfig `yaml:"pre_deploy,omitempty"`
	PostDeploy []StepConfig `yaml:"post_deploy,omitempty"`
}

// StepConfig 描述单个钩子或任务步骤：container / shell / local 三选一。
type StepConfig struct {
	Description string   `yaml:"description,omitempty"`
	Container   []string `yaml:"container,omitempty"`
	Shell       string   `yaml:"shell,omitempty"`
	Local       string   `yaml:"local,omitempty"`
	Network     string   `yaml:"network,omitempty"`
}

// TaskConfig 描述可在命令行通过 swarm run <name> 调用的 Envoy 风格远程或本地任务。
type TaskConfig struct {
	Description string   `yaml:"description,omitempty"`
	Container   []string `yaml:"container,omitempty"`
	Shell       string   `yaml:"shell,omitempty"`
	Local       string   `yaml:"local,omitempty"`
	Network     string   `yaml:"network,omitempty"`
}

// AsStep 将 TaskConfig 转为 StepConfig 复用校验与执行逻辑。
func (t TaskConfig) AsStep() StepConfig {
	return StepConfig{
		Description: t.Description,
		Container:   t.Container,
		Shell:       t.Shell,
		Local:       t.Local,
		Network:     t.Network,
	}
}

// TargetConfig 描述具体发布目标主机、域名、ACME 邮箱、环境变量文件与副本覆盖。
type TargetConfig struct {
	Host             string                     `yaml:"host"`
	Stack            string                     `yaml:"stack,omitempty"`
	Domain           string                     `yaml:"domain,omitempty"`
	ExtraDomains     []string                   `yaml:"extra_domains,omitempty"`
	ACMEEmail        string                     `yaml:"acme_email,omitempty"`
	EnvFile          string                     `yaml:"env_file,omitempty"`
	HealthURL        string                     `yaml:"health_url,omitempty"`
	HealthPath       string                     `yaml:"health_path,omitempty"`
	Platform         string                     `yaml:"platform,omitempty"`
	AdvertiseAddr    string                     `yaml:"advertise_addr,omitempty"`
	Replicas         *int                       `yaml:"replicas,omitempty"`
	PreDeployNetwork string                     `yaml:"pre_deploy_network,omitempty"`
	Env              map[string]string          `yaml:"env,omitempty"`
	Services         map[string]ServiceOverride `yaml:"services,omitempty"`
}

// ServiceOverride 允许特定目标覆盖单个服务的副本数、命令、环境变量、网络或挂载。
type ServiceOverride struct {
	Command    []string          `yaml:"command,omitempty"`
	Replicas   *int              `yaml:"replicas,omitempty"`
	Env        map[string]string `yaml:"env,omitempty"`
	Networks   []string          `yaml:"networks,omitempty"`
	ExtraHosts []string          `yaml:"extra_hosts,omitempty"`
	Volumes    []string          `yaml:"volumes,omitempty"`
	Labels     map[string]string `yaml:"labels,omitempty"`
}

// ResolvedConfig 保存已完成路径解析、默认值填充与合法性校验的目标部署配置。
type ResolvedConfig struct {
	ConfigPath string
	AppDir     string
	TargetName string
	App        AppConfig
	Target     TargetConfig
}

// LoadApp 读取并填充 swarm.yaml 的应用级默认值与路径，不要求选择发布目标。
func LoadApp(configPath string) (*AppConfig, string, error) {
	resolvedPath, err := findAppConfigPath(configPath)
	if err != nil {
		return nil, "", err
	}

	raw, err := os.ReadFile(resolvedPath)
	if err != nil {
		return nil, "", fmt.Errorf("read %s: %w", resolvedPath, err)
	}

	var app AppConfig
	if err := yaml.Unmarshal(raw, &app); err != nil {
		return nil, "", fmt.Errorf("parse %s: %w", resolvedPath, err)
	}

	appDir := filepath.Dir(resolvedPath)
	applyAppDefaults(&app, appDir)
	if err := validateAppConfig(&app); err != nil {
		return nil, "", err
	}
	return &app, resolvedPath, nil
}

// Load 读取应用配置与指定目标配置，合并默认值并返回可执行的 ResolvedConfig。
func Load(configPath, targetsDir, targetName string) (*ResolvedConfig, error) {
	app, resolvedPath, err := LoadApp(configPath)
	if err != nil {
		return nil, err
	}
	appDir := filepath.Dir(resolvedPath)

	dirOverride := strings.TrimSpace(targetsDir)
	if dirOverride == "" {
		dirOverride = strings.TrimSpace(os.Getenv("SWARM_TARGETS_DIR"))
	}
	if dirOverride != "" {
		absDir, err := filepath.Abs(dirOverride)
		if err != nil {
			return nil, fmt.Errorf("resolve targets dir %s: %w", dirOverride, err)
		}
		app.TargetsDir = absDir
	}

	targets, err := discoverTargets(app, appDir)
	if err != nil {
		return nil, err
	}

	chosenName, targetCfg, err := selectTarget(targets, strings.TrimSpace(targetName))
	if err != nil {
		return nil, err
	}

	resolved := &ResolvedConfig{
		ConfigPath: resolvedPath,
		AppDir:     appDir,
		TargetName: chosenName,
		App:        *app,
		Target:     targetCfg,
	}
	applyTargetDefaults(resolved)
	if err := validateResolvedConfig(resolved); err != nil {
		return nil, err
	}
	return resolved, nil
}

func findAppConfigPath(configPath string) (string, error) {
	if trimmed := strings.TrimSpace(configPath); trimmed != "" {
		abs, err := filepath.Abs(trimmed)
		if err != nil {
			return "", fmt.Errorf("resolve config path %s: %w", trimmed, err)
		}
		if _, err := os.Stat(abs); err != nil {
			return "", fmt.Errorf("stat config file %s: %w", abs, err)
		}
		return abs, nil
	}

	candidates := []string{"swarm.yaml", "swarm.yml", filepath.Join("deploy", "swarm.yaml"), filepath.Join("deploy", "swarm.yml")}
	for _, rel := range candidates {
		abs, err := filepath.Abs(rel)
		if err != nil {
			continue
		}
		if info, err := os.Stat(abs); err == nil && !info.IsDir() {
			return abs, nil
		}
	}
	return "", errors.New("swarm config not found: expected swarm.yaml or deploy/swarm.yaml")
}

func applyAppDefaults(app *AppConfig, appDir string) {
	if strings.TrimSpace(app.Platform) == "" {
		app.Platform = DefaultPlatform
	}
	if strings.TrimSpace(app.Dockerfile) == "" {
		app.Dockerfile = DefaultDockerfile
	}
	if !filepath.IsAbs(app.Dockerfile) {
		app.Dockerfile = filepath.Clean(filepath.Join(appDir, app.Dockerfile))
	}
	if strings.TrimSpace(app.Context) == "" {
		app.Context = appDir
	} else if !filepath.IsAbs(app.Context) {
		app.Context = filepath.Clean(filepath.Join(appDir, app.Context))
	}
	if strings.TrimSpace(app.TargetsDir) == "" {
		app.TargetsDir = DefaultTargetsDir
	}
	if !filepath.IsAbs(app.TargetsDir) {
		app.TargetsDir = filepath.Clean(filepath.Join(appDir, app.TargetsDir))
	}
	if app.KeepSecrets <= 0 {
		app.KeepSecrets = DefaultKeepSecrets
	}
	if app.Build.KeepImages <= 0 {
		app.Build.KeepImages = DefaultKeepImages
	}
	if strings.TrimSpace(app.Image) == "" && (strings.TrimSpace(app.Build.Command) != "" || strings.TrimSpace(app.Build.Mode) == "direct") {
		app.Image = app.App
	}

	if strings.TrimSpace(app.Edge.Image) == "" {
		app.Edge.Image = "traefik:v3.8"
	}
	if strings.TrimSpace(app.Edge.Network) == "" {
		app.Edge.Network = "edge"
	}
	if strings.TrimSpace(app.Edge.CertResolver) == "" {
		app.Edge.CertResolver = "letsencrypt"
	}
	if app.Edge.RefreshSeconds <= 0 {
		app.Edge.RefreshSeconds = Duration(2 * time.Second)
	}
	if app.Edge.ReadTimeout <= 0 {
		app.Edge.ReadTimeout = Duration(600 * time.Second)
	}
	if app.Edge.WriteTimeout <= 0 {
		app.Edge.WriteTimeout = Duration(600 * time.Second)
	}
	if app.Edge.IdleTimeout <= 0 {
		app.Edge.IdleTimeout = Duration(180 * time.Second)
	}

	for name, svc := range app.Services {
		app.Services[name] = normalizeServiceDefaults(svc)
	}
}

func normalizeServiceDefaults(svc ServiceConfig) ServiceConfig {
	if strings.TrimSpace(svc.SecretTarget) == "" {
		svc.SecretTarget = DefaultSecretTarget
	}
	if strings.TrimSpace(svc.SecretUID) == "" {
		svc.SecretUID = DefaultSecretUID
	}
	if strings.TrimSpace(svc.SecretGID) == "" {
		svc.SecretGID = DefaultSecretGID
	}
	if svc.Singleton {
		one := 1
		svc.Replicas = &one
		if svc.UpdateOrder == "" {
			svc.UpdateOrder = "stop-first"
		}
		if !svc.Healthcheck.Disabled && len(svc.Healthcheck.Command) == 0 {
			svc.Healthcheck.Disabled = true
		}
	}
	if svc.UpdateOrder == "" {
		svc.UpdateOrder = "start-first"
	}
	if svc.Monitor <= 0 {
		svc.Monitor = Duration(15 * time.Second)
	}
	if !svc.Healthcheck.Disabled {
		if len(svc.Healthcheck.Command) == 0 && svc.IsPublic() {
			svc.Healthcheck.Command = []string{"CMD", "/app/app", "healthcheck"}
		}
		if svc.Healthcheck.Interval <= 0 {
			svc.Healthcheck.Interval = Duration(5 * time.Second)
		}
		if svc.Healthcheck.Timeout <= 0 {
			svc.Healthcheck.Timeout = Duration(3 * time.Second)
		}
		if svc.Healthcheck.Retries <= 0 {
			svc.Healthcheck.Retries = 3
		}
		if svc.Healthcheck.StartPeriod <= 0 {
			svc.Healthcheck.StartPeriod = Duration(10 * time.Second)
		}
	}
	if svc.StopGracePeriod <= 0 {
		grace := svc.ShutdownTimeout.DurationValue() + svc.DrainDelay.DurationValue() + 28*time.Second
		if svc.ShutdownTimeout == 0 && svc.DrainDelay == 0 {
			grace = 30 * time.Second
		}
		svc.StopGracePeriod = Duration(grace)
	}
	return svc
}

type loadedTarget struct {
	baseDir string
	cfg     TargetConfig
}

func discoverTargets(app *AppConfig, appDir string) (map[string]loadedTarget, error) {
	found := make(map[string]loadedTarget, len(app.Targets))
	for name, t := range app.Targets {
		found[name] = loadedTarget{baseDir: appDir, cfg: t}
	}

	entries, err := os.ReadDir(app.TargetsDir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return found, nil
		}
		return nil, fmt.Errorf("read targets dir %s: %w", app.TargetsDir, err)
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		targetDir := filepath.Join(app.TargetsDir, name)
		cfgPath := ""
		for _, candidate := range []string{"swarm.yaml", "swarm.yml"} {
			p := filepath.Join(targetDir, candidate)
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				cfgPath = p
				break
			}
		}
		if cfgPath == "" {
			continue
		}

		raw, err := os.ReadFile(cfgPath)
		if err != nil {
			return nil, fmt.Errorf("read target config %s: %w", cfgPath, err)
		}
		var t TargetConfig
		if err := yaml.Unmarshal(raw, &t); err != nil {
			return nil, fmt.Errorf("parse target config %s: %w", cfgPath, err)
		}
		found[name] = loadedTarget{baseDir: targetDir, cfg: t}
	}
	return found, nil
}

func selectTarget(targets map[string]loadedTarget, requested string) (string, TargetConfig, error) {
	names := slices.Sorted(maps.Keys(targets))
	if requested == "" {
		if len(names) == 0 {
			return "", TargetConfig{}, errors.New("no deploy targets found; declare targets.<name> in swarm.yaml or create deploy/targets/<name>/swarm.yaml")
		}
		if len(names) > 1 {
			return "", TargetConfig{}, fmt.Errorf("multiple targets found (%s); specify one with -t <target>", strings.Join(names, ", "))
		}
		requested = names[0]
	}

	lt, ok := targets[requested]
	if !ok {
		if len(names) == 0 {
			return "", TargetConfig{}, fmt.Errorf("target %q not found (no targets configured)", requested)
		}
		return "", TargetConfig{}, fmt.Errorf("target %q not found; available targets: %s", requested, strings.Join(names, ", "))
	}

	t := lt.cfg
	if strings.TrimSpace(t.EnvFile) != "" && !filepath.IsAbs(t.EnvFile) {
		t.EnvFile = filepath.Clean(filepath.Join(lt.baseDir, t.EnvFile))
	} else if strings.TrimSpace(t.EnvFile) == "" {
		defaultEnv := filepath.Join(lt.baseDir, ".env")
		if info, err := os.Stat(defaultEnv); err == nil && !info.IsDir() {
			t.EnvFile = defaultEnv
		}
	}
	return requested, t, nil
}

func applyTargetDefaults(resolved *ResolvedConfig) {
	if strings.TrimSpace(resolved.Target.Stack) == "" {
		resolved.Target.Stack = resolved.App.App
	}
	if strings.TrimSpace(resolved.Target.HealthPath) == "" {
		resolved.Target.HealthPath = "/up"
	} else if !strings.HasPrefix(resolved.Target.HealthPath, "/") {
		resolved.Target.HealthPath = "/" + resolved.Target.HealthPath
	}
	if strings.TrimSpace(resolved.Target.PreDeployNetwork) == "" {
		resolved.Target.PreDeployNetwork = "host"
	}

	// 将目标级服务覆盖提前合并，确保校验与渲染使用同一份生效服务定义。
	for svcName, override := range resolved.Target.Services {
		svc, ok := resolved.App.Services[svcName]
		if !ok {
			continue
		}
		if len(override.Command) > 0 {
			svc.Command = slices.Clone(override.Command)
		}
		if override.Replicas != nil {
			r := *override.Replicas
			svc.Replicas = &r
		}
		if len(override.Env) > 0 {
			merged := maps.Clone(svc.Env)
			if merged == nil {
				merged = map[string]string{}
			}
			maps.Copy(merged, override.Env)
			svc.Env = merged
		}
		if len(override.Networks) > 0 {
			svc.Networks = slices.Clone(override.Networks)
		}
		if len(override.ExtraHosts) > 0 {
			svc.ExtraHosts = slices.Clone(override.ExtraHosts)
		}
		if len(override.Volumes) > 0 {
			svc.Volumes = slices.Clone(override.Volumes)
		}
		if len(override.Labels) > 0 {
			merged := maps.Clone(svc.Labels)
			if merged == nil {
				merged = map[string]string{}
			}
			maps.Copy(merged, override.Labels)
			svc.Labels = merged
		}
		resolved.App.Services[svcName] = svc
	}
}

func validateAppConfig(app *AppConfig) error {
	var errs []error
	if strings.TrimSpace(app.App) == "" {
		errs = append(errs, errors.New("swarm config: app is required"))
	}
	if strings.TrimSpace(app.Image) == "" {
		errs = append(errs, errors.New("swarm config: image is required"))
	}
	if mode := strings.TrimSpace(app.Build.Mode); mode != "" && mode != "direct" && mode != "registry" {
		errs = append(errs, fmt.Errorf("swarm config: build.mode must be direct or registry, got %q", mode))
	}
	if len(app.Services) == 0 {
		errs = append(errs, errors.New("swarm config: at least one service is required"))
	}

	for name, svc := range app.Services {
		if svc.Port < 0 || svc.Port > 65535 {
			errs = append(errs, fmt.Errorf("swarm config: services.%s.port must be between 0 and 65535", name))
		}
		if svc.UpdateOrder != "start-first" && svc.UpdateOrder != "stop-first" {
			errs = append(errs, fmt.Errorf("swarm config: services.%s.update_order must be start-first or stop-first, got %q", name, svc.UpdateOrder))
		}
		if svc.IsPublic() && svc.Port <= 0 {
			errs = append(errs, fmt.Errorf("swarm config: public service %q requires port > 0", name))
		}
		if svc.Replicas != nil && *svc.Replicas < 0 {
			errs = append(errs, fmt.Errorf("swarm config: services.%s.replicas must be non-negative", name))
		}
	}

	for i, step := range app.Hooks.PreDeploy {
		if err := validateStep(fmt.Sprintf("hooks.pre_deploy[%d]", i), step); err != nil {
			errs = append(errs, err)
		}
	}
	for i, step := range app.Hooks.PostDeploy {
		if err := validateStep(fmt.Sprintf("hooks.post_deploy[%d]", i), step); err != nil {
			errs = append(errs, err)
		}
	}
	for name, task := range app.Tasks {
		if err := validateStep("tasks."+name, task.AsStep()); err != nil {
			errs = append(errs, err)
		}
	}
	for storyName, taskNames := range app.Stories {
		if len(taskNames) == 0 {
			errs = append(errs, fmt.Errorf("swarm config: stories.%s must list at least one task", storyName))
			continue
		}
		for _, taskName := range taskNames {
			if _, ok := app.Tasks[taskName]; !ok {
				errs = append(errs, fmt.Errorf("swarm config: stories.%s references unknown task %q", storyName, taskName))
			}
		}
	}

	return errors.Join(errs...)
}

func validateStep(label string, step StepConfig) error {
	kinds := 0
	if len(step.Container) > 0 {
		kinds++
	}
	if strings.TrimSpace(step.Shell) != "" {
		kinds++
	}
	if strings.TrimSpace(step.Local) != "" {
		kinds++
	}
	if kinds != 1 {
		return fmt.Errorf("swarm config: %s must set exactly one of container, shell, or local", label)
	}
	return nil
}

func validateResolvedConfig(resolved *ResolvedConfig) error {
	var errs []error
	if strings.TrimSpace(resolved.Target.Host) == "" {
		errs = append(errs, fmt.Errorf("target %q: host is required", resolved.TargetName))
	}
	for svcName := range resolved.Target.Services {
		if _, ok := resolved.App.Services[svcName]; !ok {
			errs = append(errs, fmt.Errorf("target %q: unknown service override %q", resolved.TargetName, svcName))
		}
	}
	hasPublic := false
	for _, svc := range resolved.App.Services {
		if svc.IsPublic() {
			hasPublic = true
			break
		}
	}
	if hasPublic && strings.TrimSpace(resolved.Target.Domain) == "" {
		errs = append(errs, fmt.Errorf("target %q: domain is required when exposing public services", resolved.TargetName))
	}
	if resolved.Target.Replicas != nil && *resolved.Target.Replicas < 0 {
		errs = append(errs, fmt.Errorf("target %q: replicas must be non-negative", resolved.TargetName))
	}
	return errors.Join(errs...)
}

// EffectiveReplicas 返回某个服务在当前目标下的最终副本数。
func (r *ResolvedConfig) EffectiveReplicas(serviceName string) int {
	svc, ok := r.App.Services[serviceName]
	if !ok {
		return 1
	}
	if svc.Singleton {
		return 1
	}
	if override, ok := r.Target.Services[serviceName]; ok && override.Replicas != nil {
		return *override.Replicas
	}
	if r.Target.Replicas != nil && svc.IsPublic() {
		return *r.Target.Replicas
	}
	if svc.Replicas != nil {
		return *svc.Replicas
	}
	return 1
}

// EffectivePlatform 返回目标实际构建平台（优先采用目标级覆盖，否则使用应用默认值）。
func (r *ResolvedConfig) EffectivePlatform() string {
	if trimmed := strings.TrimSpace(r.Target.Platform); trimmed != "" {
		return trimmed
	}
	return r.App.Platform
}

// EffectiveBuildMode 返回生效的镜像构建与分发模式：未显式声明时，配置了 build.command 默认采用 direct，否则采用 registry。
func (r *ResolvedConfig) EffectiveBuildMode() string {
	if m := strings.TrimSpace(r.App.Build.Mode); m != "" {
		return m
	}
	if strings.TrimSpace(r.App.Build.Command) != "" {
		return "direct"
	}
	return "registry"
}

// ParsePlatform 将 EffectivePlatform 解析为 GOOS 与 GOARCH，缺失时默认返回 linux/amd64。
func (r *ResolvedConfig) ParsePlatform() (goos, goarch string) {
	parts := strings.SplitN(strings.TrimSpace(r.EffectivePlatform()), "/", 2)
	if len(parts) == 2 && strings.TrimSpace(parts[0]) != "" && strings.TrimSpace(parts[1]) != "" {
		return strings.TrimSpace(parts[0]), strings.TrimSpace(parts[1])
	}
	return "linux", "amd64"
}

// EffectiveHealthURL 返回部署后需要探测的外部健康检查地址（无公开服务且未配置 health_url 时返回空）。
func (r *ResolvedConfig) EffectiveHealthURL() string {
	if strings.TrimSpace(r.Target.HealthURL) != "" {
		return strings.TrimSpace(r.Target.HealthURL)
	}
	hasPublic := false
	for _, svc := range r.App.Services {
		if svc.IsPublic() {
			hasPublic = true
			break
		}
	}
	if !hasPublic || strings.TrimSpace(r.Target.Domain) == "" {
		return ""
	}
	return "https://" + strings.TrimSpace(r.Target.Domain) + r.Target.HealthPath
}

// OrderedServiceNames 返回确定性排序后的服务名称列表（web 优先，其余按字典序）。
func (r *ResolvedConfig) OrderedServiceNames() []string {
	names := slices.Sorted(maps.Keys(r.App.Services))
	idx := slices.Index(names, "web")
	if idx > 0 {
		names = append([]string{"web"}, append(names[:idx], names[idx+1:]...)...)
	}
	return names
}

// PublicServiceNames 返回所有需要对外暴露 HTTPS 路由的服务名称。
func (r *ResolvedConfig) PublicServiceNames() []string {
	var out []string
	for _, name := range r.OrderedServiceNames() {
		if r.App.Services[name].IsPublic() {
			out = append(out, name)
		}
	}
	return out
}
