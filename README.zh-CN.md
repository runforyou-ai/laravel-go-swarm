# laravel-go-swarm

[English](README.md) | 简体中文

面向 [Laravel Go](https://laravel.com/go)（`go.laravel.com`）的声明式 Docker Swarm + Traefik v3 零停机部署工具（`go tool swarm`）与运行时扩展包。

## 特性

- **声明式 `swarm.yaml`**：在项目根目录维护简洁的 `swarm.yaml`，按部署目标配置 `deploy/targets/<name>/swarm.yaml`，统一生成边缘代理与 Stack 编排定义。
- **直接通过 Docker SSH 通道调度**：全部远程操作通过 `docker -H ssh://<host>` 与 Swarm Manager 通信，Secret 经 stdin 流式创建，一次性容器任务通过规范化 `--env-file` 注入本地环境变量。
- **零停机滚动发布**：自动配置 `start-first`、`healthcheck`、`SHUTDOWN_DRAIN_DELAY` 摘流（`/up` 返回 `503` 后等待摘流再优雅停机）、`stop_grace_period` 以及 Traefik v3 流式响应 `flushinterval=-1`。
- **Envoy 风格 `hooks` / `tasks` / `stories`**：声明发布前后生命周期钩子以及 `container` / `shell` / `local` 任务编排，通过 `go tool swarm run <name>` 执行。
- **轻量运行时集成**：自动配置 Swarm Overlay 受信任代理网段（支持 `TRUSTED_PROXIES` 覆盖），原生挂载 `/app/.env` 并提供 `swarm.HandleHealthcheck` 与 `swarm.Drainer`。

## 安装

```shell
go get github.com/runforyou-ai/laravel-go-swarm
go get -tool github.com/runforyou-ai/laravel-go-swarm/cmd/swarm
```

## 运行时接入

在 `bootstrap/app.go` 中注册 `swarm.New()`：

```go
package bootstrap

import (
	swarm "github.com/runforyou-ai/laravel-go-swarm"
	laravel "go.laravel.com"
)

func Options() laravel.Options {
	return laravel.Options{
		Packages: []laravel.Package{
			swarm.New(),
		},
		// ...
	}
}
```

在入口中使用 `swarm.Run(bootstrap.Options())`；自定义 `http.Server` 生命周期时，在入口调用 `swarm.HandleHealthcheck(os.Args[1:])` 并使用 `swarm.NewDrainer("/up")` 包装路由。

## 部署命令

```shell
go tool swarm init -t prod                                      # 初始化 Docker / Swarm / edge 网络 / Traefik v3
go tool swarm init -t prod --skip-traefik                       # 仅初始化 Docker / Swarm / edge 网络（分阶段割接前预备）
go tool swarm init -t prod --traefik-only                       # 仅部署或更新 Traefik v3 边缘代理栈
go tool swarm deploy -t prod                                    # 构建推送镜像、轮换 Secret、执行 pre_deploy、滚动发布与探活
go tool swarm deploy -t prod --image ghcr.io/org/app:sha-xxx    # 直接发布指定镜像
go tool swarm render -t prod [--traefik]                        # 预览渲染出的 Stack 或 Traefik YAML
go tool swarm status -t prod [--format json]                    # 查看服务与任务状态
go tool swarm logs -t prod -F web                               # 流式查看服务日志
go tool swarm rollback -t prod                                  # 回滚 Stack 内服务
go tool swarm tasks                                             # 列出已声明的 tasks 与 stories
go tool swarm run <task-or-story> -t prod                       # 运行 Envoy 风格任务或故事编排
```
