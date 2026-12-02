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

迁移角色需要创建 schema 和 Goose 版本表的权限。Goose 使用 PostgreSQL 会话级锁串行执行应用迁移。随后在同一 schema 中按顺序应用 River 迁移。应用进程只读检查连接状态。

## 本机启动产品路由

运行 [前端构建](frontend/README.md) 以生成上游页面和生产静态资源。在本地 PostgreSQL 执行迁移，再向 Go 进程提供这些运行配置：

| 环境变量 | 用途 |
| --- | --- |
| `SYNTROFIC_TEX_DATABASE_URL` | 本机 PostgreSQL 连接。 |
| `SYNTROFIC_TEX_OIDC_ISSUER` | 本地测试 OIDC 签发方地址。 |
| `SYNTROFIC_TEX_OIDC_CLIENT_ID`、`SYNTROFIC_TEX_OIDC_CLIENT_SECRET` | 本地测试客户端，从运行环境注入。 |
| `SYNTROFIC_TEX_OIDC_REDIRECT_URL` | 指向 Go 服务的回调 URL。本机默认路径为 `/auth/callback`。 |
| `SYNTROFIC_TEX_FRONTEND_DIR` | 前端构建的产物目录，如 `frontend/dist` 的绝对路径。 |
| `SYNTROFIC_TEX_SHARING_KEY` | 启用可复用分享链接。使用 32 字节的无填充 Base64URL 编码。 |
| `SYNTROFIC_TEX_PUBLIC_URL`、`SYNTROFIC_TEX_SMTP_ADDRESS`、`SYNTROFIC_TEX_SMTP_FROM` | 配置邀请邮件的站点 URL、本地验收 SMTP 地址及发件地址。 |
| `SYNTROFIC_TEX_SMTP_USERNAME`、`SYNTROFIC_TEX_SMTP_PASSWORD` | SMTP 启用身份验证时从运行环境注入。 |

使用 `go run ./cmd/syntrofic-tex serve` 启动。通过 `/project` 打开原版项目列表及编辑器。Go 提供项目、ZIP、编辑器上传、标签、成员、邀请、聊天、批注和历史接口。CodeMirror 通过 Go/Wasm 与 ygo 提交编辑，服务在 PostgreSQL 提交后确认，重新连接时合并未确认编辑。

图片保持在内部图片服务。需要本地验收包含图片的导入时，向服务与 worker 同时注入 `SYNTROFIC_TEX_IMAGE_SERVICE_URL`、`SYNTROFIC_TEX_IMAGE_SERVICE_NAME` 和 `SYNTROFIC_TEX_IMAGE_SERVICE_PASSWORD`，使用本地图片 API。编译快照只保存图片的不可变引用及校验信息。

## 编译 worker

在本地 Linux 或 Linux 虚拟机配置 Docker 与 gVisor `runsc`，提前拉取 [固定 TeX Live 镜像](../prototypes/compile-sandbox/README.md)。使用与主服务相同的 PostgreSQL 数据库，通过 `go run ./cmd/syntrofic-tex worker` 启动编译进程。默认 Docker socket 为 `/var/run/docker.sock`，可以通过 `SYNTROFIC_TEX_DOCKER_SOCKET` 指定本地 Unix socket。使用 `SYNTROFIC_TEX_COMPILE_CONCURRENCY` 调整并行任务数，默认 2。

同一 worker 提供 SyncTeX 双向定位和 TeXcount。SyncTeX 使用已授权构建的映射，TeXcount 读取已保存的源码，可在首次编译前执行。自动编译可复用同一快照和编译参数的 PDF。编辑器的清缓存操作会取消该用户对此项目旧构建的自动复用资格。

## 本地集成测试

为各组测试准备独立的临时 PostgreSQL 数据库，分别注入对应连接串，再运行 `go test -race ./...`。测试会运行迁移并写入测试数据。

| 环境变量 | 覆盖范围 |
| --- | --- |
| `SYNTROFIC_TEX_TEST_DATABASE_URL` | 本地模拟 OIDC 签发方和持久会话。 |
| `SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL` | 项目创建、角色、文件操作、设置、导出与邀请。 |
| `SYNTROFIC_TEX_COLLAB_TEST_DATABASE_URL` | 并发 ygo 更新、只读权限、重复提交和快照持久化。 |
| `SYNTROFIC_TEX_PRODUCT_TEST_DATABASE_URL` | 带 PostgreSQL 会话的原版项目页、CSRF 和项目接口。该组还需 `SYNTROFIC_TEX_FRONTEND_DIR`。提供 `SYNTROFIC_TEX_CHROME` 可验证原版编辑器的双标签页并发、撤销和重连。 |
| `SYNTROFIC_TEX_HISTORY_TEST_DATABASE_URL` | 已保存项目的历史、版本下载、差异与恢复。 |
| `SYNTROFIC_TEX_REVIEW_TEST_DATABASE_URL` | 批注、回复、权限与 Go/Wasm 相对位置。 |
| `SYNTROFIC_TEX_CHAT_TEST_DATABASE_URL` | 客户端聊天接口、分页、角色与限流。提供前端产物和 Chrome 后验证原版聊天面板与实时连接。 |
| `SYNTROFIC_TEX_COMPILE_TEST_DATABASE_URL` | River 提交、不可变快照、停止和产物权限。 |
| `SYNTROFIC_TEX_TEST_DOCKER_SOCKET` | 在本地 Linux 运行固定 TeX Live 镜像编译验收。 |

在产品测试使用的数据库上运行真实 worker 后，给该测试设置 `SYNTROFIC_TEX_PRODUCT_TEST_REAL_COMPILE=1`，验证编译、授权 PDF 下载、自动预览缓存、原版 SyncTeX 控件和字数统计模态框。
