# Syntrofic TeX Go 主服务

Go 主服务提供原版项目页、协作编辑与项目 API。独立 worker 在本地 Linux 上执行编译和文档处理。第一次数据库迁移创建应用专用的 `syntrofic_tex` schema。

## 本地运行

使用 Go 1.26 或更高版本。在 `backend/` 中运行：

```sh
go test ./...
go run ./cmd/syntrofic-tex serve
```

默认监听 `127.0.0.1:8080`。通过 `SYNTROFIC_TEX_ADDR` 修改监听地址，通过 `SYNTROFIC_TEX_DATABASE_URL` 从运行环境注入 PostgreSQL 连接串（连接池默认上限 `SYNTROFIC_TEX_DB_MAX_OPEN_CONNS=16`、`SYNTROFIC_TEX_DB_MAX_IDLE_CONNS=4`）。使用 `go run ./cmd/syntrofic-tex all`（或设置 `SYNTROFIC_TEX_EMBED_WORKER=true`）可在单进程内同时运行 HTTP 服务与编译 worker，消除双进程内存冗余并开启进程内事件通知。

| 接口 | 返回 |
| --- | --- |
| `GET /healthz` | HTTP `204`，表示 HTTP 进程存活。 |
| `GET /readyz` | PostgreSQL 连通时返回 HTTP `204`。连接串缺失、连接失败或超时均返回 HTTP `503`。 |
| `GET /legal/source` | 已设置 `SYNTROFIC_TEX_SOURCE_ARCHIVE` 时返回 AGPL 说明。未设置时返回 HTTP `404`。 |
| `GET /source.tar.gz` | 已设置 `SYNTROFIC_TEX_SOURCE_ARCHIVE` 时返回当前修订的对应源码。未设置时返回 HTTP `404`。 |

## 数据库迁移

创建独立的 PostgreSQL 数据库。将迁移角色的连接串注入 `SYNTROFIC_TEX_DATABASE_URL`，然后执行：

```sh
go run ./cmd/syntrofic-tex migrate
```

迁移角色需要创建 schema 和 Goose 版本表的权限。Goose 使用 PostgreSQL 会话级锁串行执行应用迁移。随后在同一 schema 中按顺序应用 River 迁移。应用进程只读检查连接状态。

## 导入 Ayakaleaf Pro 6.3.4 项目

在本机使用停止写入后的 MongoDB 副本及同批次文件副本。源项目的文档应已从 Redis 刷入 MongoDB，项目历史也应已保存。`-data` 指向上游 `data` 目录的副本，其中 `history/overleaf-chunks` 存放历史，`history/overleaf-project-blobs` 和 `history/overleaf-global-blobs` 存放文件。对象存储部署可先将相同键布局的对象复制到本机目录。

从环境注入只读源库连接 `SYNTROFIC_TEX_SOURCE_MONGO_URI`、已迁移的目标连接 `SYNTROFIC_TEX_DATABASE_URL`、目标 Casdoor 签发方 `SYNTROFIC_TEX_OIDC_ISSUER`。`users.json` 使用 `{"上游用户 ID":"目标用户 ID"}` 对象，目标账号须已在 Syntrofic TeX 通过相同签发方注册。项目所有者与现有成员必须逐一映射。历史记录中没有映射的作者显示为未知，检查结果会列出相关源 ID。

```sh
go run ./cmd/syntrofic-tex migrate
go run ./cmd/syntrofic-tex-import -source local-ayakaleaf -data /path/to/source/data -users /path/to/users.json
```

用一个或多个 `-project` 限定项目，账户设置按 `-users` 中明确映射的账号导入。`-mongo-db` 默认为 `sharelatex`。保留 `-source` 名称，便于识别同一来源和重复运行。预检通过为 `ready`，确认后在相同命令末尾添加 `-apply`。每个项目和账户分别提交，重复导入相同数据为 `already_imported`，项目 ID 或映射冲突会单独报告。命令逐行输出 JSON，有项目或账户失败时退出码为 1。

导入保留项目、成员关系、正文、附件、个人标签、历史、批注、修订和聊天。账户映射还保留受支持的编辑器设置、拼写词典和教程记录。目标端已有设置优先。原版界面语言根据访问域名选择，账户数据中没有对应字段。图片原字节保存到私有对象存储（path-style S3 / `s3lite` 或本地目录夹具），含图片的项目需要提供下文的 `SYNTROFIC_TEX_S3_*` 或 `SYNTROFIC_TEX_IMAGE_STORE_DIR` 环境变量。

需要让旧分享链接继续生效时，在首次导入项目时提供与目标服务相同的 `SYNTROFIC_TEX_SHARING_KEY`。导入保留已启用的旧版读写链接、明确映射的链接成员，以及可验证的非订阅限定现代分享链接。现代旧地址通过摘要兼容，所有者在原版分享对话框中可取得新的目标地址。更改现代链接权限会使旧地址失效。重复导入保留目标项目当前分享状态。源登录凭据、会话、待接受邀请、第三方连接、无令牌的公开项目权限和订阅限定链接需按目标端能力另行配置。

历史 ID 为整数的项目使用旧版 PostgreSQL 历史库。将与 MongoDB 和文件副本同批次的只读历史库连接注入 `SYNTROFIC_TEX_SOURCE_HISTORY_POSTGRES_URL`。导入器按项目自动选择历史库，读取已确认的 PostgreSQL `chunks` 和 `project_blobs` 元数据，使用相同的 `-data` 目录读取压缩历史块及附件。旧历史只记录数字作者 ID 时，可以通过 `-postgres-history-authors /path/to/history-authors.json` 显式映射，文件格式为 `{"123":"目标用户 ID"}`。未映射的旧作者仍会列在报告中。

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
| `SYNTROFIC_TEX_ALLOW_ANONYMOUS_READ_AND_WRITE_SHARING` | 设置为 `true` 时允许旧版编辑链接授予匿名写权限。现代可复用链接的匿名访问保持只读。 |
| `SYNTROFIC_TEX_PUBLIC_URL`、`SYNTROFIC_TEX_SMTP_ADDRESS`、`SYNTROFIC_TEX_SMTP_FROM` | 配置邀请邮件的站点 URL、本地验收 SMTP 地址及发件地址。 |
| `SYNTROFIC_TEX_SMTP_USERNAME`、`SYNTROFIC_TEX_SMTP_PASSWORD` | SMTP 启用身份验证时从运行环境注入。 |

使用 `go run ./cmd/syntrofic-tex serve` 启动。通过 `/project` 打开原版项目列表及编辑器。Go 提供项目、ZIP、编辑器上传、标签、成员、邀请、聊天、批注和历史接口。CodeMirror 通过 Go/Wasm 与 ygo 提交编辑，服务在 PostgreSQL 提交后确认，重新连接时合并未确认编辑。

图片原字节保存在私有对象存储（生产为 path-style S3 / s3lite），不经过 image-service 的转换接口，以免改变编译所需的原始文件。需要本地或生产启用附图时，向服务与 worker 同时注入 `SYNTROFIC_TEX_S3_ENDPOINT`、`SYNTROFIC_TEX_S3_BUCKET`、`SYNTROFIC_TEX_S3_ACCESS_KEY_ID` 和 `SYNTROFIC_TEX_S3_SECRET_ACCESS_KEY`（或对应的 `*_FILE`）；可选 `SYNTROFIC_TEX_S3_REGION`（默认 `us-east-1`）和 `SYNTROFIC_TEX_S3_PREFIX`（默认 `syntrofic-tex/`）。本地验收也可以设置 `SYNTROFIC_TEX_IMAGE_STORE_DIR` 使用目录夹具。image-service 的对象接口已下线，代码不读取任何 `SYNTROFIC_TEX_IMAGE_SERVICE_*` 变量。编译快照只保存图片的不可变引用及校验信息。

## 管理后台

将已通过 Casdoor 登录的站内账号 ID 加入 `SYNTROFIC_TEX_ADMIN_USER_IDS`，使用逗号分隔。配置的管理员通过原版页面查看用户和项目、处理保留的回收站数据、管理 AI 权限与用量、清除站内会话并查看审计记录。账号身份和登录凭据由 Casdoor 管理。

设置 `SYNTROFIC_TEX_PROJECT_RETENTION_DAYS=90` 可自动过期已永久删除并保留满 90 天的项目。未设置或为 `0` 时保留这些项目供管理员处理。已排入清理队列的项目图片会在确认没有其他项目或历史版本引用后删除。

管理后台需要同一份本地前端构建。设置 `SYNTROFIC_TEX_ADMIN_PRODUCT_TEST_DATABASE_URL` 与 `SYNTROFIC_TEX_ADMIN_TEST_FRONTEND_DIR` 可运行 `TestProductOriginalAdminPages`，使用本地模拟 OIDC 和独立的 PostgreSQL 数据库。

## Dropbox 同步

设置 `SYNTROFIC_TEX_DROPBOX_APP_KEY`、`SYNTROFIC_TEX_DROPBOX_APP_SECRET`、`SYNTROFIC_TEX_PUBLIC_URL` 和 `SYNTROFIC_TEX_DROPBOX_ENCRYPTION_KEY`，使用 Dropbox App Folder 应用。加密密钥是 32 字节的无填充 Base64URL。可用 `SYNTROFIC_TEX_DROPBOX_APP_NAME` 配置原版编辑器显示的应用文件夹名称。

授权回调使用 `/user/dropbox/oauth/callback`，签名 webhook 使用 `/dropbox/webhook`。同步队列写入 PostgreSQL，主服务进程领取任务。只读及审核成员可同步到自己的 Dropbox，编辑者可双向同步。本地测试通过内置模拟服务验证账号及文件行为。

## 外部文献库

Zotero 和 Mendeley 各自设置客户端 ID 和密钥，主服务会在账户设置中显示对应的原版连接入口。两者共用 `SYNTROFIC_TEX_PUBLIC_URL` 和 `SYNTROFIC_TEX_REFERENCES_KEY`。后者是运行时注入的 32 字节 Base64URL 无填充加密密钥，用于保护数据库中的授权令牌。

| 服务 | 凭据变量 | 回调路径 |
| --- | --- | --- |
| Zotero | `SYNTROFIC_TEX_ZOTERO_CLIENT_ID`、`SYNTROFIC_TEX_ZOTERO_CLIENT_SECRET` | `/user/zotero/oauth/callback` |
| Mendeley | `SYNTROFIC_TEX_MENDELEY_CLIENT_ID`、`SYNTROFIC_TEX_MENDELEY_CLIENT_SECRET` | `/user/mendeley/oauth/callback` |

编辑器可导入个人库或群组库到项目中的 BibTeX 文件。库连接归属于账号，链接文件的导入者才可手动刷新。测试通过本地 HTTP 模拟服务执行授权、分页和刷新。

用 `SYNTROFIC_TEX_LINKED_FILE_TYPES=url,project_file,project_output_file` 可选择启用原版的额外链接来源。导入或刷新需要目标项目的编辑权限。项目来源还需要源项目的读取权限。构建产物刷新会重新编译源项目。公开 URL 及其重定向只连接已验证的公网地址。

## PostgreSQL 备份恢复验收

设置 `SYNTROFIC_TEX_BACKUP_TEST_SOURCE_URL` 和 `SYNTROFIC_TEX_BACKUP_TEST_TARGET_URL` 指向两个新建的本地测试数据库，再运行 `go test ./internal/postgres -run TestLocalLogicalBackupRestore -v`。测试需要同一 PostgreSQL 主版本的 `pg_dump` 和 `pg_restore`，以及 Git 命令行客户端。测试会生成样例并恢复到另一个库，检查协作状态、历史版本、成员权限、链接文件，以及应用和 River 的迁移状态。

业务备份同时覆盖 PostgreSQL 引用的私有 S3 图片对象和 Git Bridge 的仓库持久目录。测试使用 S3 测试桩或本地目录存储与独立的磁盘目录复制这两类存储，恢复后经应用读取私有 PNG 原字节，再用 Git 客户端克隆并核对恢复前推送的提交。

## Git Bridge

设置 `SYNTROFIC_TEX_ENABLE_GIT_BRIDGE=true` 启用原版账户设置里的 Git 令牌和编辑器里的克隆入口。给 `SYNTROFIC_TEX_GIT_BRIDGE_DIR` 配置 Go 主服务可读写的持久目录。备份时同时保存此目录与 PostgreSQL，后者记录 Git 对象对应的分支头及项目版本。

在账户设置生成个人令牌，用 `git` 作 HTTPS 用户名，令牌作密码。地址由编辑器提供，也可用 `git clone https://git@<站点>/git/<项目ID>`。Git 的读取及写入遵守项目角色。新仓库使用 `main`，写入要求快进到同一分支，检测到较新的在线编辑时客户端需先拉取。

使用 `SYNTROFIC_TEX_GIT_PROJECT_TEST_DATABASE_URL` 可在本机运行真实 Git 的克隆、推送、拉取和令牌撤销测试。

同一个开关启用编辑器集成面板里的项目 MCP。客户端通过 Streamable HTTP 连接 `/project/<项目ID>/mcp`，使用 `Authorization: Bearer <Git 令牌>`。原版工具与编辑器共用项目权限、文件、审阅、聊天、历史和编译。

需要通过 MCP 生成编译产物链接时，设置 `SYNTROFIC_TEX_MCP_DOWNLOAD_KEY` 为 32 字节随机密钥的无填充 Base64URL 编码，并设置 `SYNTROFIC_TEX_PUBLIC_URL`。链接有效期为五分钟，下载时再次校验签发人对该项目及该次构建的访问权限。用 `SYNTROFIC_TEX_MCP_PRODUCT_TEST_DATABASE_URL` 与 `SYNTROFIC_TEX_MCP_COMPILE_TEST_DATABASE_URL` 可分别运行本地整站和 River 验收。

## GitHub、GitLab 与 Gitea 项目同步

为启用的服务填写 `SYNTROFIC_TEX_<PROVIDER>_SYNC_CLIENT_ID` 和 `SYNTROFIC_TEX_<PROVIDER>_SYNC_CLIENT_SECRET`，其中 `<PROVIDER>` 是 `GITHUB`、`GITLAB` 或 `GITEA`。设置 `SYNTROFIC_TEX_PUBLIC_URL`，在提供方登记 `/user/<provider>-sync/oauth2/callback` 回调。自建实例通过同一前缀的 `WEB_URL` 和可选的 `API_URL` 指定地址。

`SYNTROFIC_TEX_REMOTE_GIT_KEY` 接收 32 字节密钥的无填充 Base64URL 编码，用于加密 PostgreSQL 中的授权信息。`SYNTROFIC_TEX_REMOTE_GIT_DIR` 保存各仓库的 Git 对象，也可以复用 Git Bridge 持久目录下的 `remotes`。保留数据库和对应 Git 目录，保证远端改写分支后还能比较上次同步的文件版本。

编辑器通过上游的项目同步面板显示待同步提交。只有项目所有者可导出或解除项目关联，有写权限且在远端可推送的成员可同步。冲突会保留在独立远端分支，合并后可从原面板继续同步。

## AI 助手与编译修复

设置 `SYNTROFIC_TEX_AI_ENABLED=true`、`SYNTROFIC_TEX_AI_BASE_URL`、`SYNTROFIC_TEX_AI_API_KEY` 和 `SYNTROFIC_TEX_AI_MODEL` 启用原版编辑器中的 AI 助手和编译修复建议。服务端复用 OpenAI Go SDK，可用 `SYNTROFIC_TEX_AI_API_MODE=responses` 切换到 Responses API。默认使用 Chat Completions。项目内的代码修改仍由编辑器显示为建议，再由用户确认。

可设置 `SYNTROFIC_TEX_AI_IMAGE_MODEL`、`SYNTROFIC_TEX_AI_PDF_MODEL` 选择附件模型，设置 `SYNTROFIC_TEX_AI_MAX_STEPS`、`SYNTROFIC_TEX_AI_TOKEN_QUOTA` 和 `SYNTROFIC_TEX_AI_TOKEN_QUOTA_PERIOD` 控制工具调用和每位用户的用量。配额周期支持 `month` 或 `week`。网页搜索、文档 MCP 和网页读取代理通过 `SYNTROFIC_TEX_AI_WEB_SEARCH_URL`、`SYNTROFIC_TEX_AI_WEB_SEARCH_KEY`、`SYNTROFIC_TEX_AI_DOCS_MCP_URL`、`SYNTROFIC_TEX_AI_WEB_FETCH_PROXY_URL` 分别配置。

设置 `SYNTROFIC_TEX_WORKBENCH_TEST_DATABASE_URL` 可运行 `TestProductOriginalAIEndpoints`。测试使用本地模拟模型服务，配合前端产物和 Chrome 可执行原版助手交互。

## 编译 worker

在本地 Linux 或 Linux 虚拟机配置 Docker 与 gVisor `runsc`，提前拉取 [固定 TeX Live 镜像](../prototypes/compile-sandbox/README.md)。使用与主服务相同的 PostgreSQL 数据库，通过 `go run ./cmd/syntrofic-tex worker`（或合进程 `all`）启动编译调度。默认 Docker socket 为 `/var/run/docker.sock`（通过纯 Go Docker Engine Unix Socket 直连与 `stdin`/`stdout` TAR 流传输），可以通过 `SYNTROFIC_TEX_DOCKER_SOCKET` 指定本地 Unix socket。使用 `SYNTROFIC_TEX_COMPILE_CONCURRENCY` 调整并行任务数（默认 `2`），同时 worker 根据 `/proc/meminfo` `MemAvailable` 自适应限流并发沙箱。

可选并发与内存调优变量：`SYNTROFIC_TEX_WARM_POOL_SIZE`（一次性 `runsc` 待命池大小，默认 `1`，设 `0` 关闭）、`SYNTROFIC_TEX_SANDBOX_MEMORY_MB`（标准 `pdflatex`/`latex` 内存上限 MB，默认 `512`）、`SYNTROFIC_TEX_SANDBOX_HEAVY_MEMORY_MB`（`xelatex`/`lualatex`/Python 内存上限 MB，默认 `768`）、`SYNTROFIC_TEX_MIN_FREE_MEMORY_MB`（开启并发沙箱前需保留的系统可用内存下限 MB，默认 `256`）、`SYNTROFIC_TEX_FONT_CACHE_DIR`（只读预热 `lualatex` 字体缓存目录）及 `SYNTROFIC_TEX_DISABLE_FONT_CACHE=true`。

`SYNTROFIC_TEX_COMPILE_TIMEOUT_SECONDS` 设置 TeX 执行时限，默认与自托管上游相同，为 180 秒。主服务和 worker 使用相同配置，队列保存任务提交时的值，浏览器与 MCP 等待状态时另留出沙箱准备和收尾时间。

同一 worker 提供 SyncTeX 双向定位和 TeXcount。SyncTeX 使用已授权构建的映射，TeXcount 读取已保存的源码，可在首次编译前执行。自动编译可复用同一快照和编译参数的 PDF。同一用户在项目内修改 TeX 正文时，编译可继续使用上次成功构建的目录、交叉引用和参考文献辅助文件。更换主文档、编译选项或非 TeX 输入会重新生成辅助文件。编辑器的从头重新编译操作清空此项目的个人缓存，之前的构建产物可以继续读取。

主服务与 worker 共用 `SYNTROFIC_TEX_TEXLIVE_PROFILES`，取值为包含 `name`、`image`、`description`、`user` 的 JSON 数组。`name` 使用原编辑器的 TeX Live 选项名，例如 `texlive-full:2025.1`，`image` 使用本机已有的 `repository@sha256:…` 或 `sha256:…`，`user` 默认 `tex`。`SYNTROFIC_TEX_TEXLIVE_DEFAULT` 指定新项目的默认选项，未设置时使用固定的 TeX Live Full 2026.1。旧项目保留所选版本；使用已移除版本的项目可在编辑器中选择可用版本后编译。

通过 `SYNTROFIC_TEX_PNG2PDF_IMAGE` 给主服务和 worker 同时配置本机固定转换镜像，编辑器就会显示原版「优化图片」设置。pdfLaTeX 编译会在另一个断网沙箱无损转换符合大小条件的慢速 PNG，保留项目源文件字节。`SYNTROFIC_TEX_PNG2PDF_MIN_BYTES` 默认 1048576。镜像和优化设置分别计入预览与辅助文件的缓存键。

```sh
docker build -t syntrofic-tex-png2pdf:0.6.3 - < internal/texexec/png2pdf.Dockerfile
export SYNTROFIC_TEX_PNG2PDF_IMAGE="$(docker image inspect --format '{{.Id}}' syntrofic-tex-png2pdf:0.6.3)"
```

### 从外部页面打开项目

公开的 `/devs` 保留原版开发者页面和可运行示例。`GET /docs` 接收链接参数，`POST /docs` 接收表单或 JSON。可传入 LaTeX 片段、一个或多个文件地址或 ZIP 地址，并指定项目名称、编译器和主文档。URL 导入共享项目 ZIP 的文件体积上限和图片存储。跨站表单提交后在本站确认，再创建项目。登录续接使用十分钟内一次有效的链接。

### LaTeX 帮助文档

设置 `SYNTROFIC_TEX_ENABLE_LEARN=true` 和可写的 `SYNTROFIC_TEX_LEARN_CACHE_DIR`，可启用原版 Documentation 导航与 `/learn` 页面。`SYNTROFIC_TEX_LEARN_URL` 默认为 `https://learnwiki.overleaf.com`。页面按访问写入本地缓存，五分钟后重新获取，可用 `SYNTROFIC_TEX_LEARN_CACHE_AGE` 修改。远端暂时不可用时继续显示已有页面。

### 文档转换

给 Go 主服务和 worker 同时设置 `SYNTROFIC_TEX_ENABLE_PANDOC=true`。启动 worker 前，在本地 Docker 中准备固定的 Pandoc 镜像。

```sh
docker pull docker.io/pandoc/core:3.9@sha256:bfca0ecc070ece31b6f56ba668446ab2dc9c973047eebb57b4d0710de8b91d0b
```

Word 和 Markdown 可从项目列表导入为 LuaLaTeX 项目。编辑器可导出 Word 文件，或下载带媒体的 Markdown 与 HTML ZIP。Go worker 在断网的 gVisor 沙箱内转换，导出下载链接在转换完成后有效一分钟。

### 模板库

在主服务设置 `SYNTROFIC_TEX_ENABLE_TEMPLATES=true` 打开 `/templates`。用 `SYNTROFIC_TEX_TEMPLATE_MANAGER_IDS`（与站点管理员 `SYNTROFIC_TEX_ADMIN_USER_IDS`）登记管理员的本站用户 ID，用 `SYNTROFIC_TEX_TEMPLATE_CATEGORIES` 配置分类。两项均用逗号分隔。发布从指定的成功构建读取源文件和 PDF，公开模板的预览图由私有对象存储（S3/`s3lite` 或 `SYNTROFIC_TEX_IMAGE_STORE_DIR`）保存。

在本地 Linux 构建固定版本 Poppler 镜像，并把不可变镜像 ID 注入 worker。

```sh
docker build -t syntrofic-tex-poppler:25.12.0 - < internal/texexec/poppler.Dockerfile
export SYNTROFIC_TEX_POPPLER_IMAGE="$(docker image inspect --format '{{.Id}}' syntrofic-tex-poppler:25.12.0)"
```

### Python Runner

给主服务和 worker 同时设置 `SYNTROFIC_TEX_ENABLE_PYTHON=true`。启动 worker 前，在本地 Docker 中准备固定的 Jupyter SciPy 镜像。

```sh
docker pull quay.io/jupyter/scipy-notebook:python-3.13.14@sha256:85973d03f05c14f4da9c07b65e1eb24e05c4fa2cc40bf1092bcd18a7ea086945
```

Python 在断网的 gVisor 沙箱执行。编辑器显示实时输出和错误，可停止运行，并通过原版上传入口确认生成文件。需要定制依赖时，通过 `SYNTROFIC_TEX_PYTHON_IMAGE` 注入本地已存在的固定镜像摘要。

这条路径就是编辑器 Run。`syntroficPythonRunner` 为真时，面板调用上述 HTTP API。该标志为假时，编辑器使用上游 `pyodide.worker.ts`，供与上游面板对照。`prototypes/python-browser` 单独探测 `js`、`pyodide.ffi` 和 `pyodide.http`。gVisor 上的 `TestPinnedPythonRunner` 子测试 `browser modules unavailable` 要求 `js`、`pyodide.ffi`、`pyodide.http` 和 `micropip` 报 `ModuleNotFoundError`。换成 Chromium 执行器前要完成的 120 秒时限、项目快照挂载和 Pyodide 运行时文件见 [PLAN.md](../PLAN.md) 的编辑器 Python 运行路径一节。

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

同时设置 `SYNTROFIC_TEX_ENABLE_PANDOC=true` 与 `SYNTROFIC_TEX_PRODUCT_TEST_PANDOC=1` 可验证原版文档导入及导出。设置 `SYNTROFIC_TEX_TEST_PANDOC=1` 和本地 Docker socket，可独立验证固定 Pandoc 镜像的中文与媒体转换。

启用真实模板 worker 后，给独立的浏览器测试数据库配置 `SYNTROFIC_TEX_TEST_TEMPLATES_BROWSER_DATABASE_URL` 和 `SYNTROFIC_TEX_TEST_TEMPLATES_REAL_WORKER=1`，运行 `TestProductTemplateGalleryInOriginalBrowser`。本地私有对象存储测试替身验证预览的保存和下载。

设置 `SYNTROFIC_TEX_PYTHON_TEST_DATABASE_URL` 并为该数据库启动启用 Python 的 worker，可跑通编辑器、River、PostgreSQL 和 gVisor 的本地链路。

## 发布包

在仓库根目录运行 `scripts/build-release.sh`。脚本编译 `syntrofic-tex`，调用 `backend/frontend/build.sh` 构建前端，并把结果写入 `dist/release`。`SYNTROFIC_TEX_RELEASE_DIR` 可改输出目录。

目录里有四个文件。`syntrofic-tex` 的子命令是 `serve`、`all`、`migrate`、`worker` 和 `version`。`frontend.tar.gz` 打包前端构建目录。`source.tar.gz` 是这一修订的对应源码。Syntrofic TeX 是 Ayakaleaf Pro `pro-v6.3.4` 的修改版本，许可证为 AGPL-3.0。`manifest.json` 记录 git HEAD、工作区是否有未提交改动、Go 版本、Node 版本、每个产物的 SHA-256，以及源码中固定的 TeX Live 2026.1、Pandoc 3.9 和 Jupyter SciPy 镜像引用。

```sh
./scripts/build-release.sh
./dist/release/syntrofic-tex version
```

`version` 的输出等于 `manifest.json` 里的 `revision`，也等于 `source.tar.gz` 里的 `REVISION`。工作区干净时，修订号是完整的 git HEAD。有未提交改动时，修订号在 HEAD 后面加上 `-dirty`。部署时把 `source.tar.gz` 提供给网络用户，见 [提供对应源码](../docs/deploy.md#提供对应源码)。

同一台机器上连续运行两次，产物 SHA-256 相同。两次运行要使用同一个 Go 版本和同一个 Node 版本，并且中间不改源码。脚本设置 `CGO_ENABLED=0`、`-trimpath` 和 `-buildvcs=false`。调用环境中的 `GOFLAGS` 不参与这次构建。前端使用固定临时目录 `/tmp/syntrofic-tex-frontend-release`。`frontend.tar.gz` 和 `source.tar.gz` 都按路径排序，并把文件时间、属主和权限写成固定值。

在命令前设置 `GOOS` 和 `GOARCH` 可以交叉编译。目标不是本机系统时，脚本不执行二进制，只把目标系统写入清单。

核对校验和：

```sh
./scripts/verify-release.sh
```

脚本比对 `manifest.json` 里的 SHA-256。不一致时退出码为 1。部署和回滚见 [部署与回滚](../docs/deploy.md)。

发布包不包含 Docker Compose，也不运行上游 Overleaf 的 GHCR 发布流程。Poppler 和 PNG 转换镜像在部署机器上本地构建，清单不记录它们的摘要。
