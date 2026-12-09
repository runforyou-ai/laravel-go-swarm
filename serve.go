package swarm

import (
	"cmp"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/crypt"
	"go.laravel.com/web"
	"golang.org/x/net/netutil"
)

type serveArgs struct {
	host string
	port *int
}

// Run 是接入 Swarm 健康探针与零停机摘流的统一应用入口：
//   - 当首参数为 healthcheck 或 swarm:healthcheck 时直接执行探针并退出；
//   - 当运行 serve（或无子命令）且 SHUTDOWN_DRAIN_DELAY 大于 0 时，收到退出信号先切换健康检查为 503 并等待摘流，再优雅停机；
//   - 其余情况完整透传给 Laravel Go 原生运行流。
func Run(options laravel.Options) {
	if handled, err := HandleHealthcheck(os.Args[1:]); handled {
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	sa, isServe := parseServeArgs(os.Args[1:])
	if !isServe {
		laravel.Run(options)
		return
	}

	opts := options
	swarmPkg := findSwarmPackage(opts.Packages)

	origLogHandler := opts.LogHandler
	var appLogHandler slog.Handler
	opts.LogHandler = func(next slog.Handler, env *config.Env) (slog.Handler, error) {
		if origLogHandler != nil {
			wrapped, err := origLogHandler(next, env)
			if err != nil {
				return nil, err
			}
			next = wrapped
		}
		appLogHandler = next
		return next, nil
	}

	app, err := laravel.New(opts)
	if err != nil {
		exitWithError(err)
	}
	defer func() {
		if closeErr := app.Close(); closeErr != nil {
			slog.Warn("swarm: close laravel app failed", "error", closeErr)
		}
	}()

	cfg, err := resolveServeConfig(opts, swarmPkg)
	if err != nil {
		exitWithError(err)
	}

	if cfg.DrainDelay <= 0 {
		if err := app.Run(context.Background()); err != nil {
			exitWithError(err)
		}
		return
	}

	if err := runServeWithDrain(app, sa, cfg, options.Env == nil, appLogHandler); err != nil {
		exitWithError(err)
	}
}

func parseServeArgs(args []string) (serveArgs, bool) {
	if len(args) == 0 {
		return serveArgs{}, true
	}
	if args[0] != "serve" {
		return serveArgs{}, false
	}

	var sa serveArgs
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.StringVar(&sa.host, "host", "", "")
	fs.Func("port", "", func(value string) error {
		port, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || port < 0 || port > 65535 {
			return errors.New("invalid port")
		}
		sa.port = &port
		return nil
	})
	if err := fs.Parse(args[1:]); err != nil || fs.NArg() > 0 {
		return serveArgs{}, false
	}
	return sa, true
}

func findSwarmPackage(packages []laravel.Package) *Package {
	for _, pkg := range packages {
		if found, ok := pkg.(*Package); ok {
			return found
		}
	}
	return nil
}

func resolveServeConfig(opts laravel.Options, pkg *Package) (Config, error) {
	if pkg != nil {
		return pkg.Config(), nil
	}
	env := opts.Env
	if env == nil {
		env = config.ReadEnv(config.Root())
	}
	cfg := readConfig(env)
	if err := env.Err(); err != nil {
		return Config{}, err
	}
	if err := cfg.Validate(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func runServeWithDrain(app *laravel.App, sa serveArgs, cfg Config, exportEnv bool, logHandler slog.Handler) error {
	if exportEnv {
		if err := config.ReadEnv(config.Root()).Export(); err != nil {
			return err
		}
	}
	if logHandler != nil {
		slog.SetDefault(slog.New(logHandler))
	}

	ctx := context.Background()
	if err := validateAppKey(app.Context(ctx)); err != nil {
		return err
	}

	srvCfg := app.Config().Server
	port := srvCfg.Port
	if sa.port != nil {
		port = *sa.port
	}
	addr := net.JoinHostPort(cmp.Or(sa.host, srvCfg.Host), strconv.Itoa(port))

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	if maxConns := srvCfg.MaxConnections; maxConns > 0 {
		ln = netutil.LimitListener(ln, maxConns)
	}

	sigCtx, release := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(sigCtx, release)
	defer release()

	c := console.New(os.Stdin, os.Stdout, os.Stderr)
	return serveWithDrain(sigCtx, app, ln, NewDrainer(cfg.HealthPath), cfg.DrainDelay, logHandler, c)
}

func validateAppKey(ctx context.Context) error {
	if _, err := crypt.From(ctx); err != nil && !errors.Is(err, crypt.ErrMissingKey) {
		return err
	}
	return nil
}

func serveWithDrain(
	ctx context.Context,
	app *laravel.App,
	ln net.Listener,
	drainer *Drainer,
	drainDelay time.Duration,
	logHandler slog.Handler,
	c *console.Console,
) error {
	if err := validateAppKey(app.Context(context.Background())); err != nil {
		_ = ln.Close()
		return err
	}

	if logHandler == nil {
		logHandler = slog.Default().Handler()
	}

	reqCtx, cutOff := context.WithCancelCause(context.Background())
	defer cutOff(nil)

	// 不设整请求 ReadTimeout 与 WriteTimeout，支持长时上传与 SSE 流式响应。
	server := &http.Server{
		Handler:           drainer.Wrap(app),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       2 * time.Minute,
		BaseContext:       func(net.Listener) context.Context { return reqCtx },
		ErrorLog:          slog.NewLogLogger(logHandler, slog.LevelWarn),
	}

	served := make(chan error, 1)
	go func() {
		served <- server.Serve(ln)
	}()

	c.Infof("Server running at `http://%s`. Press Ctrl+C to stop.", ln.Addr())

	select {
	case err := <-served:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
	}

	drainer.Wait(drainDelay)

	timeout := app.Config().Server.ShutdownTimeout
	if timeout <= 0 {
		timeout = 20 * time.Second
	}
	c.Infof("Stopping. Waiting up to %s for the work in progress.", timeout)

	deadline, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	cutShort := false
	if err := server.Shutdown(deadline); err != nil {
		cutOff(web.ErrShutdown)
		moment, momentCancel := context.WithTimeout(context.Background(), time.Second)
		_ = server.Shutdown(moment)
		momentCancel()
		_ = server.Close()
		cutShort = true
	}

	if err := app.WaitBackground(deadline); err != nil || cutShort {
		c.Warnf("Stopped with work still in progress after %s.", timeout)
	}

	if err := <-served; err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func exitWithError(err error) {
	code := 1
	if exit, ok := errors.AsType[*console.ExitError](err); ok {
		code, err = exit.Code, exit.Err
	}
	if err != nil {
		console.New(nil, os.Stdout, os.Stderr).Error(err.Error())
	}
	if panicked, ok := errors.AsType[*web.PanicError](err); ok {
		_, _ = os.Stderr.Write(panicked.Stack)
	}
	os.Exit(code)
}
