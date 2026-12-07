package swarm

import (
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.laravel.com/config"
)

const (
	// DefaultHealthPath 是默认的健康检查路由路径。
	DefaultHealthPath = "/up"

	// DefaultProbeTimeout 是容器健康检查请求默认超时时间。
	DefaultProbeTimeout = 2 * time.Second
)

var defaultProxies = []string{
	"127.0.0.1/32",
	"::1/128",
	"10.0.0.0/8",
	"172.16.0.0/12",
	"192.168.0.0/16",
}

// DefaultProxies 返回适用于本地回环与 Docker Swarm Overlay 网络的默认受信任代理网段切片副本。
func DefaultProxies() []string {
	return slices.Clone(defaultProxies)
}

// Config 定义 Swarm 扩展包的运行时配置项。
type Config struct {
	// TrustedProxies 配置受信任的反向代理 IP、CIDR 或 "*"（默认 TRUSTED_PROXIES，留空使用 Swarm Overlay 默认网段）。
	TrustedProxies []string
	// HealthPath 配置健康检查端点路径（默认 SWARM_HEALTH_PATH="/up"）。
	HealthPath string
	// ProbeTimeout 配置探活 HTTP 请求超时时间（默认 SWARM_PROBE_TIMEOUT="2s"）。
	ProbeTimeout time.Duration
	// DrainDelay 配置服务停止前先让健康检查返回 503 的摘流等待时长（默认 SHUTDOWN_DRAIN_DELAY=0）。
	DrainDelay time.Duration
	// DisableTrustedProxies 为 true 时保留应用自身的 Middleware.Proxies 配置（默认 SWARM_DISABLE_TRUSTED_PROXIES=false）。
	DisableTrustedProxies bool
}

// DefaultConfig 返回带有生产默认值的 Config。
func DefaultConfig() Config {
	return Config{
		TrustedProxies: DefaultProxies(),
		HealthPath:     DefaultHealthPath,
		ProbeTimeout:   DefaultProbeTimeout,
	}
}

// Validate 校验 Config 字段合法性并返回所有错误。
func (c Config) Validate() error {
	var errs []error
	for _, entry := range c.TrustedProxies {
		if err := validateProxyEntry(entry); err != nil {
			errs = append(errs, fmt.Errorf("swarm: invalid trusted proxy %q: %w", entry, err))
		}
	}
	if !strings.HasPrefix(c.HealthPath, "/") {
		errs = append(errs, fmt.Errorf("swarm: health_path %q must start with '/'", c.HealthPath))
	}
	if c.ProbeTimeout <= 0 {
		errs = append(errs, errors.New("swarm: probe_timeout must be greater than zero"))
	}
	if c.DrainDelay < 0 {
		errs = append(errs, errors.New("swarm: drain_delay must be zero or positive"))
	}
	return errors.Join(errs...)
}

// ParseTrustedProxies 解析逗号分隔的受信任代理 IP 或 CIDR；空字符串返回 DefaultProxies()。
func ParseTrustedProxies(raw string) ([]string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultProxies(), nil
	}

	parts := strings.Split(trimmed, ",")
	proxies := make([]string, 0, len(parts))
	for _, part := range parts {
		entry := strings.TrimSpace(part)
		if entry == "" {
			continue
		}
		if err := validateProxyEntry(entry); err != nil {
			return nil, fmt.Errorf("invalid TRUSTED_PROXIES entry %q: %w", entry, err)
		}
		proxies = append(proxies, entry)
	}
	if len(proxies) == 0 {
		return DefaultProxies(), nil
	}
	return proxies, nil
}

// ParseDrainDelay 解析 SHUTDOWN_DRAIN_DELAY：支持纯整数秒（如 "2"）或 Go Duration（如 "2s"），空值返回 0。
func ParseDrainDelay(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs < 0 {
			return 0, fmt.Errorf("SHUTDOWN_DRAIN_DELAY must be non-negative, got %d", secs)
		}
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil {
		return 0, fmt.Errorf("parse SHUTDOWN_DRAIN_DELAY %q: %w", raw, err)
	}
	if d < 0 {
		return 0, fmt.Errorf("SHUTDOWN_DRAIN_DELAY must be non-negative, got %s", d)
	}
	return d, nil
}

// parsePositiveDuration 解析正时长字符串，支持 Go Duration（如 "2s"）或正整数秒。
func parsePositiveDuration(raw string) (time.Duration, error) {
	trimmed := strings.TrimSpace(raw)
	if secs, err := strconv.Atoi(trimmed); err == nil {
		if secs <= 0 {
			return 0, errors.New("must be a positive duration")
		}
		return time.Duration(secs) * time.Second, nil
	}
	d, err := time.ParseDuration(trimmed)
	if err != nil || d <= 0 {
		return 0, errors.New("must be a positive duration")
	}
	return d, nil
}

func validateProxyEntry(entry string) error {
	if entry == "*" {
		return nil
	}
	if _, err := netip.ParseAddr(entry); err == nil {
		return nil
	}
	if _, err := netip.ParsePrefix(entry); err == nil {
		return nil
	}
	return errors.New("must be '*', an IP address, or a CIDR prefix")
}

func readConfig(env *config.Env) Config {
	defaults := DefaultConfig()
	return Config{
		TrustedProxies:        env.Value("TRUSTED_PROXIES", defaults.TrustedProxies, ParseTrustedProxies),
		HealthPath:            normalizeHealthPath(env.String("SWARM_HEALTH_PATH", defaults.HealthPath)),
		ProbeTimeout:          env.Value("SWARM_PROBE_TIMEOUT", defaults.ProbeTimeout, parsePositiveDuration),
		DrainDelay:            env.Value("SHUTDOWN_DRAIN_DELAY", defaults.DrainDelay, ParseDrainDelay),
		DisableTrustedProxies: env.Bool("SWARM_DISABLE_TRUSTED_PROXIES", false),
	}
}

func normalizeHealthPath(path string) string {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return DefaultHealthPath
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "/" + trimmed
	}
	return trimmed
}
