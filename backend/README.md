# Syntrofic TeX Go 主服务

当前提供 HTTP 探针、PostgreSQL 连接和独立迁移命令。第一次迁移创建应用专用的 `syntrofic_tex` schema。

## 本地运行

使用 Go 1.25 或更高版本。在 `backend/` 中运行：

```sh
go test ./...
go run ./cmd/syntrofic-tex serve
```

默认监听 `127.0.0.1:8080`。通过 `SYNTROFIC_TEX_ADDR` 修改监听地址，通过 `SYNTROFIC_TEX_DATABASE_URL` 从运行环境注入 PostgreSQL 连接串。

| 接口 | 返回 |
| --- | --- |
| `GET /healthz` | HTTP `204`，表示 HTTP 进程存活。 |
| `GET /readyz` | PostgreSQL 连通时返回 HTTP `204`。连接串缺失、连接失败或超时均返回 HTTP `503`。 |

## 数据库迁移

创建独立的 PostgreSQL 数据库。将迁移角色的连接串注入 `SYNTROFIC_TEX_DATABASE_URL`，然后执行：

```sh
go run ./cmd/syntrofic-tex migrate
```

迁移角色需要创建 schema 和 Goose 版本表的权限。Goose 使用 PostgreSQL 会话级锁串行执行迁移。应用进程只读检查连接状态，发布流程用迁移命令管理 schema。
