package swarm

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/console"
)

// Run 是接入 Swarm 探针的统一应用入口：当首参数为 healthcheck 或 swarm:healthcheck 时直接执行探针，
// 其余参数交由 laravel.Run 启动应用。
func Run(options laravel.Options) {
	if handled, err := HandleHealthcheck(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	laravel.Run(options)
}

// HandleHealthcheck 判断命令行参数是否为 healthcheck 或 swarm:healthcheck，若是则直接发起 HTTP 探针，不初始化应用内核。
func HandleHealthcheck(args []string) (bool, error) {
	if len(args) == 0 {
		return false, nil
	}
	if args[0] != "healthcheck" && args[0] != "swarm:healthcheck" {
		return false, nil
	}

	targetURL, err := ResolveProbeURL(args[1:])
	if err != nil {
		return true, err
	}

	timeout := DefaultProbeTimeout
	if raw := strings.TrimSpace(os.Getenv("SWARM_PROBE_TIMEOUT")); raw != "" {
		parsed, err := parsePositiveDuration(raw)
		if err != nil {
			return true, fmt.Errorf("invalid SWARM_PROBE_TIMEOUT %q: %w", raw, err)
		}
		timeout = parsed
	}

	return true, Probe(context.Background(), targetURL, timeout)
}

// ResolveProbeURL 返回探测目标 URL；优先采用首参数指定地址，否则结合 SERVER_PORT（默认 8080）与 SWARM_HEALTH_PATH（默认 /up）构造本机地址。
func ResolveProbeURL(args []string) (string, error) {
	return resolveProbeURL(args, "")
}

func resolveProbeURL(args []string, defaultPath string) (string, error) {
	if len(args) > 0 && strings.TrimSpace(args[0]) != "" {
		return strings.TrimSpace(args[0]), nil
	}

	portRaw := strings.TrimSpace(os.Getenv("SERVER_PORT"))
	if portRaw == "" {
		portRaw = "8080"
	}
	port, err := strconv.Atoi(portRaw)
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("invalid SERVER_PORT %q: must be between 1 and 65535", portRaw)
	}

	path := defaultPath
	if path == "" {
		path = os.Getenv("SWARM_HEALTH_PATH")
	}
	path = normalizeHealthPath(path)
	return "http://127.0.0.1:" + strconv.Itoa(port) + path, nil
}

// Probe 对 targetURL 发送 GET 请求，仅当响应状态码为 200 OK 时返回 nil。
func Probe(ctx context.Context, targetURL string, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = DefaultProbeTimeout
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return fmt.Errorf("build healthcheck request %s: %w", targetURL, err)
	}
	client := &http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("healthcheck request %s: %w", targetURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthcheck %s returned status %d", targetURL, resp.StatusCode)
	}
	return nil
}

// Drainer 在收到退出信号后先将健康检查端点切换为 503 Service Unavailable，协助负载均衡摘流。
type Drainer struct {
	healthPath string
	draining   atomic.Bool
}

// NewDrainer 创建平滑摘流控制器，healthPath 默认为 "/up"。
func NewDrainer(healthPath string) *Drainer {
	return &Drainer{healthPath: normalizeHealthPath(healthPath)}
}

// Start 立即开启摘流状态，后续健康检查请求将返回 503。
func (d *Drainer) Start() {
	d.draining.Store(true)
}

// Draining 返回当前是否处于摘流状态。
func (d *Drainer) Draining() bool {
	return d.draining.Load()
}

// Wrap 包装 HTTP Handler，处于摘流状态时对健康检查路径直接返回 503。
func (d *Drainer) Wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d != nil && d.draining.Load() && r.URL.Path == d.healthPath {
			http.Error(w, "service draining", http.StatusServiceUnavailable)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// Wait 先开启摘流状态，并在 delay 大于 0 时阻塞等待负载均衡摘流完成。
func (d *Drainer) Wait(delay time.Duration) {
	d.Start()
	if delay <= 0 {
		return
	}
	slog.Info("draining traffic before http shutdown", "delay", delay)
	timer := time.NewTimer(delay)
	defer timer.Stop()
	<-timer.C
}

type healthcheckCommand struct {
	pkg *Package
	url string
}

func (*healthcheckCommand) Name() string {
	return "swarm:healthcheck"
}

func (*healthcheckCommand) Description() string {
	return "Probe the local Swarm service health endpoint"
}

func (cmd *healthcheckCommand) Flags(flags *flag.FlagSet) {
	flags.StringVar(&cmd.url, "url", "", "Override target healthcheck URL")
}

func (cmd *healthcheckCommand) Run(ctx context.Context, c *console.Console) error {
	cfg := cmd.pkg.Config()
	targetURL, err := resolveProbeURL([]string{cmd.url}, cfg.HealthPath)
	if err != nil {
		return err
	}
	if err := Probe(ctx, targetURL, cfg.ProbeTimeout); err != nil {
		return err
	}
	c.Successf("healthcheck OK (%s)", targetURL)
	return nil
}
