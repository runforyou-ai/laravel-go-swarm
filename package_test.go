package swarm_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	laravel "go.laravel.com"
	"go.laravel.com/config"
	"go.laravel.com/laraveltest"
	"go.laravel.com/routing"
	"go.laravel.com/web"

	swarm "github.com/runforyou-ai/laravel-go-swarm"
)

func TestPackageConfiguresDefaultOverlayProxies(t *testing.T) {
	t.Parallel()

	cfg := laraveltest.Config()
	cfg.App.URL = "https://app.example.com"

	app, err := laravel.New(laravel.Options{
		Config: cfg,
		Env:    config.NewEnv(nil),
		Packages: []laravel.Package{
			swarm.New(),
		},
		Routes: laravel.Routes{
			Health: "/up",
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/proxy-info", func(r *web.Request) *web.Response {
					return web.JSON(map[string]string{
						"ip":       r.IP(),
						"full_url": r.FullURL(),
					})
				})
			},
		},
	})
	if err != nil {
		t.Fatalf("laravel.New: %v", err)
	}
	defer app.Close()

	req := httptest.NewRequest(http.MethodGet, "/proxy-info", nil)
	req.RemoteAddr = "10.0.1.5:41234"
	req.Host = "10.0.1.5:8080"
	req.Header.Set("X-Forwarded-Proto", "https")
	req.Header.Set("X-Forwarded-Host", "app.example.com")
	req.Header.Set("X-Forwarded-For", "203.0.113.10")

	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("got status %d, body=%s", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()
	if !strings.Contains(body, `"ip":"203.0.113.10"`) {
		t.Fatalf("expected forwarded client IP in %s", body)
	}
	if !strings.Contains(body, `"full_url":"https://app.example.com/proxy-info"`) {
		t.Fatalf("expected https full_url in %s", body)
	}
}

func TestPackageRejectsInvalidTrustedProxiesEnv(t *testing.T) {
	t.Parallel()

	_, err := laravel.New(laravel.Options{
		Config: laraveltest.Config(),
		Env:    config.NewEnv(map[string]string{"TRUSTED_PROXIES": "not-a-cidr"}),
		Packages: []laravel.Package{
			swarm.New(),
		},
	})
	if err == nil || !strings.Contains(err.Error(), "TRUSTED_PROXIES") {
		t.Fatalf("expected TRUSTED_PROXIES validation error, got %v", err)
	}
}

func TestPackageAppliesTrustedProxiesAndHealthCommand(t *testing.T) {
	t.Parallel()

	client := laraveltest.New(t, laravel.Options{
		Packages: []laravel.Package{
			swarm.New(func(cfg *swarm.Config) {
				cfg.TrustedProxies = []string{"172.18.0.0/16"}
			}),
		},
		Routes: laravel.Routes{
			Health: "/up",
			Web: func(route *routing.Router, _ *config.Config) {
				route.Get("/check-cfg", func(r *web.Request) *web.Response {
					return web.JSON(swarm.From(r).Config().TrustedProxies)
				})
			},
		},
	})
	client.Get("/up").AssertOK()
	client.Get("/check-cfg").AssertOK().AssertSee("172.18.0.0/16")
}

func TestHandleHealthcheck(t *testing.T) {
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/up" {
			http.NotFound(w, r)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "draining", http.StatusServiceUnavailable)
	}))
	defer failSrv.Close()

	if handled, err := swarm.HandleHealthcheck([]string{"serve"}); handled || err != nil {
		t.Fatalf("serve should not be handled by healthcheck: handled=%v err=%v", handled, err)
	}

	if handled, err := swarm.HandleHealthcheck([]string{"healthcheck", okSrv.URL + "/up"}); !handled || err != nil {
		t.Fatalf("expected OK healthcheck, handled=%v err=%v", handled, err)
	}

	if handled, err := swarm.HandleHealthcheck([]string{"swarm:healthcheck", failSrv.URL + "/up"}); !handled || err == nil {
		t.Fatalf("expected 503 healthcheck error, handled=%v err=%v", handled, err)
	}

	t.Setenv("SERVER_PORT", "bad-port")
	if _, err := swarm.ResolveProbeURL(nil); err == nil {
		t.Fatal("expected invalid SERVER_PORT error")
	}

	port := strings.TrimPrefix(okSrv.URL, "http://127.0.0.1:")
	t.Setenv("SERVER_PORT", port)
	t.Setenv("SWARM_HEALTH_PATH", "/up")
	resolved, err := swarm.ResolveProbeURL(nil)
	if err != nil {
		t.Fatalf("ResolveProbeURL: %v", err)
	}
	if resolved != okSrv.URL+"/up" {
		t.Fatalf("got resolved URL %q, want %q", resolved, okSrv.URL+"/up")
	}
	if handled, err := swarm.HandleHealthcheck([]string{"healthcheck"}); !handled || err != nil {
		t.Fatalf("expected env-resolved healthcheck OK, handled=%v err=%v", handled, err)
	}
}

func TestParseDrainDelay(t *testing.T) {
	t.Parallel()

	cases := []struct {
		raw     string
		want    time.Duration
		wantErr bool
	}{
		{raw: "", want: 0},
		{raw: "0", want: 0},
		{raw: "3", want: 3 * time.Second},
		{raw: "1500ms", want: 1500 * time.Millisecond},
		{raw: "-1", wantErr: true},
		{raw: "abc", wantErr: true},
	}

	for _, tc := range cases {
		got, err := swarm.ParseDrainDelay(tc.raw)
		if tc.wantErr {
			if err == nil {
				t.Errorf("ParseDrainDelay(%q): expected error", tc.raw)
			}
			continue
		}
		if err != nil {
			t.Errorf("ParseDrainDelay(%q): unexpected error: %v", tc.raw, err)
			continue
		}
		if got != tc.want {
			t.Errorf("ParseDrainDelay(%q) = %s, want %s", tc.raw, got, tc.want)
		}
	}
}

func TestDrainer(t *testing.T) {
	t.Parallel()

	drainer := swarm.NewDrainer("/up")
	h := drainer.Wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok:" + r.URL.Path))
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/up", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("before drain got %d, want 200", rec.Code)
	}

	drainer.Wait(5 * time.Millisecond)
	if !drainer.Draining() {
		t.Fatal("expected Draining() to be true")
	}

	recUp := httptest.NewRecorder()
	h.ServeHTTP(recUp, httptest.NewRequest(http.MethodGet, "/up", nil))
	if recUp.Code != http.StatusServiceUnavailable {
		t.Fatalf("/up while draining got %d, want 503", recUp.Code)
	}

	recAPI := httptest.NewRecorder()
	h.ServeHTTP(recAPI, httptest.NewRequest(http.MethodGet, "/api/version", nil))
	if recAPI.Code != http.StatusOK {
		t.Fatalf("/api/version while draining got %d, want 200", recAPI.Code)
	}
}
