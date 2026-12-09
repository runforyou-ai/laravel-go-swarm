package swarm

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/console"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"
)

func TestParseServeArgs(t *testing.T) {
	t.Parallel()

	p8080 := 8080
	p0 := 0

	cases := []struct {
		name     string
		args     []string
		wantOK   bool
		wantHost string
		wantPort *int
	}{
		{name: "empty", args: nil, wantOK: true},
		{name: "serve", args: []string{"serve"}, wantOK: true},
		{name: "host_and_port", args: []string{"serve", "--host=0.0.0.0", "--port=8080"}, wantOK: true, wantHost: "0.0.0.0", wantPort: &p8080},
		{name: "port_zero", args: []string{"serve", "--port", "0"}, wantOK: true, wantPort: &p0},
		{name: "short_help", args: []string{"-h"}, wantOK: false},
		{name: "long_help", args: []string{"--help"}, wantOK: false},
		{name: "version", args: []string{"--version"}, wantOK: false},
		{name: "serve_help", args: []string{"serve", "--help"}, wantOK: false},
		{name: "migrate", args: []string{"migrate", "--force"}, wantOK: false},
		{name: "route_list", args: []string{"route:list"}, wantOK: false},
		{name: "bad_port", args: []string{"serve", "--port=99999"}, wantOK: false},
		{name: "unknown_flag", args: []string{"serve", "--unknown=1"}, wantOK: false},
		{name: "extra_arg", args: []string{"serve", "extra"}, wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			got, ok := parseServeArgs(tc.args)
			if ok != tc.wantOK {
				t.Fatalf("parseServeArgs(%v) ok = %v, want %v", tc.args, ok, tc.wantOK)
			}
			if !ok {
				return
			}
			if got.host != tc.wantHost {
				t.Fatalf("host = %q, want %q", got.host, tc.wantHost)
			}
			switch {
			case tc.wantPort == nil && got.port != nil:
				t.Fatalf("port = %d, want nil", *got.port)
			case tc.wantPort != nil && (got.port == nil || *got.port != *tc.wantPort):
				t.Fatalf("port = %v, want %d", got.port, *tc.wantPort)
			}
		})
	}
}

func TestServeWithDrainEndToEnd(t *testing.T) {
	t.Parallel()

	cfg := laraveltest.Config()
	cfg.Server.ShutdownTimeout = 5 * time.Second

	pkg := New(func(sc *Config) {
		sc.DrainDelay = 120 * time.Millisecond
	})

	slowStarted := make(chan struct{})
	app, err := laravel.New(laravel.Options{
		Config: cfg,
		Env:    config.NewEnv(nil),
		Packages: []laravel.Package{
			pkg,
		},
		Routes: laravel.Routes{
			Health: "/up",
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/ok", func(*web.Request) *web.Response {
					return web.Text("ok")
				})
				route.Get("/slow", func(*web.Request) *web.Response {
					close(slowStarted)
					time.Sleep(160 * time.Millisecond)
					return web.Text("slow-done")
				})
			},
		},
	})
	if err != nil {
		t.Fatalf("laravel.New: %v", err)
	}
	defer app.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	baseURL := "http://" + ln.Addr().String()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var out bytes.Buffer
	c := console.New(nil, &out, io.Discard)
	serveErr := make(chan error, 1)
	go func() {
		serveErr <- serveWithDrain(ctx, app, ln, NewDrainer(pkg.Config().HealthPath), pkg.Config().DrainDelay, nil, c)
	}()

	httpClient := &http.Client{Timeout: 2 * time.Second}

	// 启动后健康检查与业务端点均返回 200。
	waitHealth := time.Now().Add(time.Second)
	for {
		resp, err := httpClient.Get(baseURL + "/up")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(waitHealth) {
			t.Fatal("server did not become ready in time")
		}
		time.Sleep(10 * time.Millisecond)
	}

	respOK, err := httpClient.Get(baseURL + "/ok")
	if err != nil {
		t.Fatalf("GET /ok before drain: %v", err)
	}
	respOK.Body.Close()
	if respOK.StatusCode != http.StatusOK {
		t.Fatalf("GET /ok before drain = %d, want 200", respOK.StatusCode)
	}

	// 发起在途慢请求并在确认进入 handler 后触发停机信号。
	type slowResult struct {
		status int
		body   string
		err    error
	}
	slowDone := make(chan slowResult, 1)
	go func() {
		resp, err := httpClient.Get(baseURL + "/slow")
		if err != nil {
			slowDone <- slowResult{err: err}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		slowDone <- slowResult{status: resp.StatusCode, body: string(body)}
	}()

	<-slowStarted
	cancel()

	// 摘流窗口内：/up 立即返回 503，同时 /ok 仍保持 200。
	wait503 := time.Now().Add(time.Second)
	for {
		resp, err := httpClient.Get(baseURL + "/up")
		if err != nil {
			t.Fatalf("GET /up during drain: %v", err)
		}
		resp.Body.Close()
		if resp.StatusCode == http.StatusServiceUnavailable {
			break
		}
		if time.Now().After(wait503) {
			t.Fatalf("/up did not switch to 503 during drain, last status=%d", resp.StatusCode)
		}
		time.Sleep(10 * time.Millisecond)
	}

	respDuringOK, err := httpClient.Get(baseURL + "/ok")
	if err != nil {
		t.Fatalf("GET /ok during drain: %v", err)
	}
	respDuringOK.Body.Close()
	if respDuringOK.StatusCode != http.StatusOK {
		t.Fatalf("GET /ok during drain = %d, want 200", respDuringOK.StatusCode)
	}

	// 摘流结束并完成优雅停机，在途慢请求正常拿到 200 响应。
	if err := <-serveErr; err != nil {
		t.Fatalf("serveWithDrain returned error: %v", err)
	}
	sr := <-slowDone
	if sr.err != nil || sr.status != http.StatusOK || strings.TrimSpace(sr.body) != "slow-done" {
		t.Fatalf("in-flight slow request = %+v, want 200 slow-done", sr)
	}
}

func TestServeWithDrainRejectsInvalidAppKey(t *testing.T) {
	t.Parallel()

	cfg := laraveltest.Config()
	cfg.App.Key = "not-a-valid-key"

	app, err := laravel.New(laravel.Options{
		Config: cfg,
		Env:    config.NewEnv(nil),
	})
	if err != nil {
		t.Fatalf("laravel.New: %v", err)
	}
	defer app.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}

	err = serveWithDrain(context.Background(), app, ln, NewDrainer(DefaultHealthPath), 50*time.Millisecond, nil, console.New(nil, io.Discard, io.Discard))
	if err == nil || errors.Is(err, http.ErrServerClosed) {
		t.Fatalf("expected invalid APP_KEY error, got %v", err)
	}
}
