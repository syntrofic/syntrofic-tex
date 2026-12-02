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

## 本机启动产品路由

运行 [前端构建](frontend/README.md) 以生成上游页面和生产静态资源。在本地 PostgreSQL 执行迁移，再向 Go 进程提供这些运行配置：

| 环境变量 | 用途 |
| --- | --- |
| `SYNTROFIC_TEX_DATABASE_URL` | 本机 PostgreSQL 连接。 |
| `SYNTROFIC_TEX_OIDC_ISSUER` | 本地测试 OIDC 签发方地址。 |
| `SYNTROFIC_TEX_OIDC_CLIENT_ID`、`SYNTROFIC_TEX_OIDC_CLIENT_SECRET` | 本地测试客户端，从运行环境注入。 |
| `SYNTROFIC_TEX_OIDC_REDIRECT_URL` | 指向 Go 服务的回调 URL。本机默认路径为 `/auth/callback`。 |
| `SYNTROFIC_TEX_FRONTEND_DIR` | 前端构建的产物目录，如 `frontend/dist` 的绝对路径。 |

使用 `go run ./cmd/syntrofic-tex serve` 启动，访问 `/project` 进入上游项目列表。项目列表、创建、文件树操作、设置、元数据、下载和公告已经走 Go API。协作后端以 PostgreSQL 事务确认正文和文档版本，并同步更新供项目导出及编译读取的快照。原版编辑器的协作连接、邀请和编译入口在后续迁移接入。

## 本地集成测试

为各组测试准备独立的临时 PostgreSQL 数据库，分别注入对应连接串，再运行 `go test -race ./...`。测试会运行迁移并写入测试数据。

| 环境变量 | 覆盖范围 |
| --- | --- |
| `SYNTROFIC_TEX_TEST_DATABASE_URL` | 本地模拟 OIDC 签发方和持久会话。 |
| `SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL` | 项目创建、角色、文件操作、设置与导出。 |
| `SYNTROFIC_TEX_COLLAB_TEST_DATABASE_URL` | 并发 ygo 更新、只读权限、重复提交和快照持久化。 |
| `SYNTROFIC_TEX_PRODUCT_TEST_DATABASE_URL` | 带 PostgreSQL 会话的原版项目页、CSRF 和项目接口。该组还需 `SYNTROFIC_TEX_FRONTEND_DIR`。 |
