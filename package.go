// Package swarm 为 Laravel Go 应用提供 Docker Swarm + Traefik 运行时集成、零依赖容器健康探针与平滑摘流辅助工具。
//
// 在 bootstrap/app.go 中安装扩展包：
//
//	laravel.Options{
//		Packages: []laravel.Package{
//			swarm.New(),
//		},
//	}
package swarm

import (
	"context"
	"slices"
	"sync"

	laravel "go.laravel.com"
)

// Package 向 Laravel Go 应用注册 Swarm Overlay 受信任代理网段与 swarm:healthcheck 控制台命令。
type Package struct {
	configure []func(cfg *Config)

	mu  sync.RWMutex
	cfg Config
}

// New 创建 Swarm 扩展包实例；可选的 configure 回调会在读取环境变量之后依次执行。
func New(configure ...func(cfg *Config)) *Package {
	return &Package{configure: configure}
}

// Register 读取环境变量配置、校验并注册服务、代理中间件配置与 swarm:healthcheck 命令。
func (p *Package) Register(app *laravel.Registrar) error {
	cfg := readConfig(app.Env())
	for _, change := range p.configure {
		if change != nil {
			change(&cfg)
		}
	}
	if err := cfg.Validate(); err != nil {
		return err
	}

	p.mu.Lock()
	p.cfg = cfg
	p.mu.Unlock()

	app.Services(p)
	if !cfg.DisableTrustedProxies {
		proxies := slices.Clone(cfg.TrustedProxies)
		app.Middleware(func(m *laravel.Middleware) {
			m.Proxies = slices.Clone(proxies)
		})
	}
	app.Commands(&healthcheckCommand{pkg: p})

	return nil
}

// From 从 ctx 中取出已注册的 *Package 实例。
func From(ctx context.Context) *Package {
	return laravel.ServicesOf[*Package](ctx)
}

// Config 返回当前生效配置的一份副本。
func (p *Package) Config() Config {
	p.mu.RLock()
	defer p.mu.RUnlock()

	cfg := p.cfg
	cfg.TrustedProxies = slices.Clone(p.cfg.TrustedProxies)
	return cfg
}
