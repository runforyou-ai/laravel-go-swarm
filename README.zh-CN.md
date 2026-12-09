# laravel-go-swarm

[English](README.md) | 简体中文

面向 [Laravel Go](https://laravel.com/go)（`go.laravel.com`）的声明式 Docker Swarm + Traefik v3 零停机部署工具（`go tool swarm`）与运行时扩展包。

## 特性

- **声明式 `swarm.yaml`**：在项目根目录维护简洁的 `swarm.yaml`，声明服务拓扑、镜像构建模式（`direct` 本机编译直传目标机打包，或 `registry` 推送仓库）、钩子与任务编排，并按目标配置 `deploy/targets/<name>/swarm.yaml`。
- **直接通过 Docker SSH 通道调度**：全部远程操作通过 `docker -H ssh://<host>` 与 Swarm Manager 通信，Secret 经 stdin 流式创建；在 `direct` 模式下在本机完成交叉编译后直接通过 SSH 上下文在目标宿主机组装运行镜像。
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

在入口中使用 `swarm.Run(bootstrap.Options())`（自动处理 `healthcheck` 探针，并在配置了 `SHUTDOWN_DRAIN_DELAY` 或 `swarm.yaml` 的 `drain_delay` 时先切换 `/up` 返回 `503` 等待摘流再优雅停机）；若使用自定义 `http.Server`，也可单独调用 `swarm.HandleHealthcheck(os.Args[1:])` 与 `swarm.NewDrainer("/up")`。

## 前置条件

目标服务器已安装 Docker Engine、SSH 部署用户可直接执行 `docker` 命令，且 `80` / `443` 端口空闲供 Traefik 使用。

## 部署命令

```shell
go tool swarm init -t prod                                      # 初始化 Swarm / edge 网络 / Traefik v3 边缘栈
go tool swarm build -t prod                                     # 执行镜像构建（direct 直传组装或 registry 推送）并输出镜像标签
go tool swarm deploy -t prod                                    # 构建镜像、轮换 Secret、执行 pre_deploy、滚动发布与探活
go tool swarm deploy -t prod --image ghcr.io/org/app:sha-xxx    # 直接发布指定镜像
go tool swarm render -t prod [--traefik]                        # 预览渲染出的 Stack 或 Traefik YAML
go tool swarm status -t prod [--format json]                    # 查看服务与任务状态
go tool swarm logs -t prod -F web                               # 流式查看服务日志
go tool swarm rollback -t prod                                  # 回滚 Stack 内服务
go tool swarm tasks                                             # 列出已声明的 tasks 与 stories
go tool swarm run <task-or-story> -t prod                       # 运行 Envoy 风格任务或故事编排
```
