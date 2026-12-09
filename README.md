# laravel-go-swarm

English | [简体中文](README.zh-CN.md)

Declarative Docker Swarm + Traefik v3 zero-downtime deployment CLI (`go tool swarm`) and runtime `laravel.Package` for [Laravel Go](https://laravel.com/go) (`go.laravel.com`).

## Features

- **Declarative `swarm.yaml`**: Define services, build mode (`direct` or `registry`), edge proxy options, hooks, tasks, and stories in `swarm.yaml`, paired with per-target `deploy/targets/<name>/swarm.yaml`.
- **Direct SSH Docker Execution & Stdin Secrets**: Runs remote Swarm operations over `docker -H ssh://<host>`, streams `.env` secrets via stdin, and supports cross-compiling locally and assembling runtime images directly on the target host without a registry.
- **Zero-downtime Rolling Deploys**: Generates `start-first` update policies, HTTP health probes, `SHUTDOWN_DRAIN_DELAY` draining (`503` on `/up` before `server.Shutdown`), `stop_grace_period`, and Traefik v3 streaming (`flushinterval=-1`).
- **Envoy-style `hooks`, `tasks`, and `stories`**: Configure `pre_deploy` / `post_deploy` lifecycle hooks alongside named `container` / `shell` / `local` tasks and stories invoked via `go tool swarm run <name>`.
- **Laravel Go Runtime Integration**: Registers Swarm Overlay trusted proxies (`TRUSTED_PROXIES`), mounts secrets at `/app/.env`, and provides `swarm.HandleHealthcheck` and `swarm.Drainer`.

## Installation

```shell
go get github.com/runforyou-ai/laravel-go-swarm
go get -tool github.com/runforyou-ai/laravel-go-swarm/cmd/swarm
```

## Runtime Quick Start

Install `swarm.New()` in `bootstrap/app.go`:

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

Use `swarm.Run` in `main.go` (automatically handles `healthcheck` probes and `SHUTDOWN_DRAIN_DELAY` draining before `server.Shutdown`):

```go
func main() {
	swarm.Run(bootstrap.Options())
}
```

When using a custom `http.Server`, you can still call `swarm.HandleHealthcheck(os.Args[1:])` and wrap handlers with `swarm.NewDrainer("/up")`.

Swarm mounts `.env` secrets at `/app/.env` (`0400`, UID/GID `65532`), where `go.laravel.com` reads them natively at startup.

## Requirements

The target host has Docker Engine installed (accessible to the SSH deploy user) and ports `80` / `443` available for Traefik.

## Deployment Quick Start

Create `swarm.yaml` at the repository root:

```yaml
app: myapp
platform: linux/amd64

build:
  mode: direct
  command: |
    CGO_ENABLED=0 GOOS="$SWARM_GOOS" GOARCH="$SWARM_GOARCH" go build -trimpath -ldflags="-s -w" -o "$SWARM_OUT/app" .

services:
  web:
    command: ["serve"]
    port: 8080
    streaming: true
    shutdown_timeout: 120s
    drain_delay: 2s
  scheduler:
    command: ["schedule:work"]
    singleton: true

hooks:
  pre_deploy:
    - container: ["migrate", "--force"]

tasks:
  migrate:
    description: Run database migrations
    container: ["migrate", "--force"]
```

Create `deploy/targets/prod/swarm.yaml` (gitignored under `deploy/targets/`):

```yaml
host: root@203.0.113.10
domain: app.example.com
acme_email: ops@example.com
env_file: .env
replicas: 1
```

Initialize a Swarm manager host and deploy:

```shell
go tool swarm init -t prod
go tool swarm deploy -t prod
```

Other commands:

```shell
go tool swarm build -t prod
go tool swarm deploy -t prod --image ghcr.io/org/myapp:sha-abc1234
go tool swarm render -t prod [--traefik]
go tool swarm status -t prod [--format json]
go tool swarm logs -t prod -F web
go tool swarm rollback -t prod
go tool swarm tasks
go tool swarm run migrate -t prod
```
