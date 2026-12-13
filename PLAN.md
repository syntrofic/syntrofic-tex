# Syntrofic TeX 架构与实施计划

更新于 2026-12-02

Syntrofic TeX 基于 [Ayakaleaf Pro `pro-v6.3.4`](https://github.com/ayaka-notes/ayakaleaf-pro/releases/tag/pro-v6.3.4) 二次开发。应用后端统一用 Go，浏览器负责编辑器交互和显示，浏览器侧的协作逻辑也用 Go 编译为 Wasm。并发合并、编译隔离、身份认证和任务队列复用开源组件。项目代码负责权限、数据一致性、版本恢复和编译流程。

## 上游体验一致性

以 Ayakaleaf Pro `pro-v6.3.4`（`71ca3ee`）为基准，直接沿用上游前端源码、模板、样式和资源。Go 接管后端行为和页面所需的启动数据。协作迁移只在编辑器适配层接入 Go/Wasm，保持界面现有的布局、文案和操作反馈。Casdoor 入口遵循 Syntrofic 的统一认证约定。

用同一个项目样本和权限身份在上游与 Go 实现上比对。覆盖项目列表、编辑器与文件树、打开与切换文档、编辑和保存状态、多用户光标、历史与批注、编译和 PDF 预览。对静态界面使用相同的浏览器尺寸、语言、主题和字体做截图比对，对动态行为同时检查用户操作与页面反馈。独立原型用于验证协作和编译组件，产品验收以接入原版前端后的结果为准。

## 模块与开源组件

主服务和编译进程各自独立部署。**PostgreSQL 已确认为主数据库**，持久化项目数据、已确认的协作状态和编译任务都写入 PostgreSQL。

| 模块 | 复用组件 | Syntrofic TeX 负责 |
| --- | --- | --- |
| 浏览器与 PDF 预览 | Ayakaleaf 编辑器、CodeMirror 6、PDF.js | 沿用 LaTeX 编辑、语法和预览界面。将编辑事务、选区和光标接到 Go/Wasm，并接入源码与 PDF 双向定位。 |
| Go 主服务 | Go 标准库 `net/http` | 提供页面入口、静态资源和 API。组装身份、项目、协作、历史、文件、编译 API 和集成模块。 [net/http](https://pkg.go.dev/net/http) |
| 身份认证 | Casdoor、`go-oidc`、`golang.org/x/oauth2` | 页面只提供一个「登录或注册」入口并直跳 Casdoor。采用授权码和 PKCE S256，校验 `state`、`nonce`、签名、`iss` 和 `aud`。以 `(iss, sub)` 唯一绑定用户，邮箱用作联系信息。 [go-oidc](https://github.com/coreos/go-oidc) · [Go OAuth2](https://pkg.go.dev/golang.org/x/oauth2) |
| 项目与权限 | Go 业务模块、PostgreSQL | 定义项目、文件树、成员角色和邀请。项目权限统一覆盖 HTTP、协作连接、历史、下载和 Git 入口。 |
| 项目 MCP | 官方 Go MCP SDK、Git Bridge 令牌 | 复用项目权限、历史、实时协作和编译服务，提供原版 33 个工具。编译产物链接使用独立密钥签名并在下载时复核权限。 [Go MCP SDK](https://github.com/modelcontextprotocol/go-sdk) |
| 实时协作 | Deln0r/ygo，原型固定 `v1.57.0` | 主服务和 Go/Wasm 共用并发合并核心，按文件同步正文。接入在线状态、光标、撤销、断线重连及持久化后的保存确认。 [ygo 源码](https://github.com/Deln0r/ygo/tree/v1.57.0) |
| 版本历史、批注与修订追踪 | ygo 文档快照与相对位置、PostgreSQL | 定义项目整体修订、作者、恢复规则和批注权限。跨文件版本由项目层管理，批注锚点随正文编辑移动。 [ygo 源码](https://github.com/Deln0r/ygo/tree/v1.57.0) |
| 数据访问与迁移 | PostgreSQL、pgx、goose | 各模块定义数据接口、表结构、事务与迁移。Ayakaleaf 数据按导入流程映射到新模型。 [pgx](https://github.com/jackc/pgx) · [goose](https://github.com/pressly/goose) |
| 项目文件与编译产物 | 私有持久卷、path-style S3 / `s3lite`、Go 标准库 `archive/zip` | 控制项目文件和产物下载权限，保存不可变的文件引用，支持 ZIP 导入导出。项目图片保持私有原字节保存，并在编译前按原路径写入快照。以原格式和原内容的验证结果确定图片导入范围。 [archive/zip](https://pkg.go.dev/archive/zip) |
| 编译 API 与任务队列 | River、PostgreSQL | 生成固定项目快照，将编译记录与任务写入同一事务，管理重试、取消、状态和产物关联。 [River 事务入队](https://riverqueue.com/docs/transactional-enqueueing) |
| 编译执行 | 独立 Go 编译进程，Docker、gVisor `runsc` 的 `systrap` 模式，TeX Live 和 `latexmk` | 编译进程领取任务、挂载输入、限制资源、收集产物。容器运行时权限仅授予编译进程。TeX Live 从 Ayakaleaf 镜像起步，交付时锁定镜像摘要。 [gVisor Docker 接入](https://gvisor.dev/docs/user_guide/quick_start/docker/) · [运行平台](https://gvisor.dev/docs/user_guide/platforms/) · [TeX Live 镜像](https://github.com/ayaka-notes/texlive-full) |
| 文档导入与导出 | Pandoc 官方 3.9 镜像、River、gVisor | 调度 Word 与 Markdown 导入，以及 Word、Markdown、HTML 导出。读取指定项目快照，在沙箱内转换，限时提供有权限的下载。 [Pandoc 官方镜像](https://github.com/pandoc/dockerfiles) |
| 模板库 | Poppler、Goldmark、path-style S3 / `s3lite` | 从同一成功构建发布源文件与 PDF，用沙箱生成两种尺寸的预览图，支持从公开版本复制到私人项目。 |
| Python Runner | Jupyter SciPy 镜像、River、gVisor | 用服务端 CPython 保存运行输入、流式传回输出和错误，处理取消并将生成文件交回编辑器。 |
| 外部文献库 | Zotero Web API、Mendeley Catalog API、Go OAuth1/OAuth2 | 连接账号、列出个人或群组文献库，将导出的 BibTeX 写入文件树并按导入者权限刷新。 |
| Git 集成 | go-git | 实现仓库操作、项目映射和权限。用 Git smart HTTP 提供克隆、拉取及推送，同一事务提交项目树和分支头。 [go-git](https://github.com/go-git/go-git) |
| 运维观测 | Go 标准库 `log/slog`、Prometheus Go 客户端 | 提供结构化日志、健康检查和指标，观察协作连接错误、队列积压、编译时长及失败率。 [log/slog](https://pkg.go.dev/log/slog) · [Prometheus Go 客户端](https://github.com/prometheus/client_golang) |

AI 和远端存储集成在第四阶段按上游协议、数据格式和实例配置逐项对照。

## 协作保存与编译版本

1. 每个可编辑文件有独立协作文档，绑定稳定的文件 ID。浏览器就地显示输入，通过协作连接提交更新。主服务校验当前项目权限，合并更新，持久化后确认保存。断线后按文档状态补齐更新，重复提交可安全重放。
2. 项目修订记录文件树、每份正文的确认版本与附件引用。初期采用编译时生成完整快照。快照涵盖项目主文件、编译配置和同一修订中的全部输入，供重复编译、预览和历史恢复使用。
3. 用户点击编译时，前端先等本地待提交编辑得到确认，再携带该版本发起请求。主服务锁定相应项目快照，在一个事务里保存编译记录和入队。重试使用同一快照与编译参数。
4. 每次编译分配独立工作目录和沙箱。沙箱默认断网，以低权限用户运行，只读挂载输入，并提供独立可写的工作和输出目录。对 CPU、内存、进程数、执行时间及输出体积设限。任务成功后发布 PDF、日志和 SyncTeX，失败或取消时记录结果并清理工作目录。采用 rootless Docker 时，验收 cgroup v2 和 systemd 的资源限制。 [Docker 资源限制](https://docs.docker.com/engine/security/rootless/tips/#limiting-resources)

## 本地迁移进度

- Go 已提供原版项目列表、编辑器、邀请和旧链接确认页面。Chrome 验证了邮件邀请、可复用链接和旧版阅读及编辑链接的接受流程。匿名访客默认只读取获准的项目。旧版编辑链接的匿名写权限由实例显式启用，撤销链接后，当前访客访问和协作连接随之失效。
- Go 已承接 OIDC、会话、基础成员权限、文件树、设置、LaTeX 元数据、ZIP 导入导出和项目标签。本地测试使用模拟 OIDC 签发方和回环图片 API，验证私有图片保留原字节的流程。
- 原版 CodeMirror 通过 Go/Wasm 维护 ygo 副本，继续使用上游界面的连接、保存状态和协作光标。两页并发写入、撤销重做、断线后的缺失更新和页面重载时未确认编辑的恢复已在 Chrome 与 PostgreSQL 验证。协作数据、文档版本和项目修订在同一事务中提交。
- 已用实际 River worker、固定摘要的 TeX Live 镜像和本地 gVisor 验证编译与 PDF 下载、源码和 PDF 双向定位以及 TeXcount。自动编译可复用同一快照和参数的成功产物，手动编译启动新任务。清缓存后下一次编译生成新产物，打开中的 PDF 可继续读取其原构建。PostgreSQL 与固定 TeX Live 沙箱已验证跨正文修订继续使用辅助文件、按用户隔离与清缓存。
- 自托管版默认开放完整项目历史，普通成员可在编辑器和 MCP 读取超过 24 小时的已保存版本。编译默认时限为 180 秒，与原版一致。任务入队时记录时限，通过实际 gVisor 沙箱验证超时结果。
- Chrome 已验证文件树的新建、改名、移动和删除会同步到另一标签页，原版 Uppy 能上传多文件及嵌套目录。覆盖正文时保留文档 ID 并同步到打开中的协作副本。
- 已迁移历史时间线、作者、标签、文本及文件树差异、历史 ZIP、文件和项目恢复。Chrome 在原版历史面板验证了查看中文差异、恢复版本及回放该版本的批注和修订标记。新表保留启用后记录的批注与修订状态。
- 已迁移实时聊天及批注。Chrome 验证了聊天收发、编辑、删除，及批注在另一页收到、随正文移动并在刷新后恢复。批注支持回复、解决、重开和删除。
- 已迁移实时修订追踪。Chrome 用独立的审核者与项目拥有者会话验证了新增与删除标记、接受和拒绝后双页同步，以及审阅模式刷新后保留。
- 个人主题、字体、语言及拼写词典已写入 PostgreSQL。原版账户与会话页面通过跨浏览器上下文测试。账户身份字段由 Casdoor 管理，本应用可撤销其他本站会话。
- 真实 Pandoc 3.9 和 gVisor 通过了 Word 与 Markdown 导入、Word/Markdown/HTML 导出、中文与内嵌图片往返。Chrome 从原版菜单导入 Markdown 并下载了 Word 文件。
- 本机运行 Ayakaleaf Pro 6.3.4 ARM64 镜像作为对照。普通账号、同一示例项目、Chrome 浅色模式与 1400×900 视口下，项目列表和编辑器首屏的截图逐像素一致。浏览器另行验证了系统主题切换和原版符号面板的插入操作。 [上游镜像](https://github.com/ayaka-notes/ayakaleaf-pro/pkgs/container/overleaf-pro)
- 同一对照已覆盖浅色与深色，以及 1400×900 和 390×844。浅色的项目列表、编辑器、展开的文件树、新建文件和外观页与上游逐像素一致。深色的项目列表、新建文件和外观页也一致。窄屏浅色的项目列表、编辑器和展开的文件树一致，窄屏深色的项目列表和展开的文件树也一致。深色桌面编辑器和展开后的文件树各有 1485 个像素不同。窄屏深色编辑器有 1990 个像素不同。分享对话框在浅色有 45331 个像素不同，在深色有 40274 个像素不同。
- 已迁移模板发布、公开浏览、模板版本 PDF 和 ZIP、复制为项目以及管理操作。Chrome 已从原版编辑器走通编译、发布、浏览、下载、复制、修改及删除，并由真实 TeX Live 和 Poppler 沙箱生成 PDF 和预览。
- Python Runner 的 Go API 和 River worker 已通过本地 PostgreSQL 与 gVisor 验证。Chrome 已在原版面板验证即时编辑、运行、实时输出、停止和嵌套文件回写。沙箱已对齐常见末尾表达式的显示，并在长输出时保留最终异常。兼容镜像已纳入 Shapely、Biopython、Astropy、XGBoost、OpenCV、lxml 和 PyMuPDF，并加入五份锁文件 wheel，即 asciitree 0.3.3、atomicwrites 1.4.1、peewee 3.17.9、screed 1.1.3 和 vrplib 2.0.1。通用 wheel 已进入三批，第一批 22 个，第二批 28 个，第三批 47 个。盘点里的 125 个通用 wheel 已有 123 个进入锁文件。`pytest-httpx` 0.30.0 要求 `httpx` 0.27，与锁定的 `httpx` 0.28.1 冲突，所以没有安装。`python-magic` 0.4.27 在导入时加载 `libmagic.so.1`。基础镜像里没有这个库，所以没有安装。双架构原生 wheel 第一批加入 25 个包，第二批加入 40 个包。锁文件从 206 个发行包增至 247 个。`mypy` 带入 `mypy-extensions` 1.2.0。ARM64 镜像 sha256:12bd610cbaa94cf544335c82d68adbfbe917bd23af34aee8d58b995686989597 的断网 smoke 与 TestCompatiblePythonImage 已通过。对照 pyodide-packages.csv 的 `wheels-both`，112 个候选里未进入锁文件的有 9 个。`lightgbm`、`casadi`、`opencv-python` 和 `soundfile` 需要基础镜像里没有的系统库。镜像继续使用已锁定的 `opencv-python-headless`。`pygame-ce` 和 `pyxel` 依赖 SDL。`tiktoken` 编码时要从网络下载词表。`sourmash` 在 gVisor 里解释器退出时收到 SIGSEGV。发行包 `xgboost` 要求 `nvidia-nccl-cu12`。镜像使用已锁定的 `xgboost-cpu`。这 9 个不安装。固定运行时拒绝导入 js、pyodide.ffi、pyodide.http 和 micropip。编辑器 Run 使用服务端 CPython。浏览器 Pyodide 探针的位置见编辑器 Python 运行路径一节。
- 已用固定版本的 Ayakaleaf MongoDB 快照验证迁移预检、正式写入与重复执行，并用独立的 PostgreSQL 源、目标库验证旧版数字历史 ID 和已确认历史分片。导入器保留项目和文件 ID、成员、附件、快照、作者、标签、聊天及批注和修订。历史元数据可来自 MongoDB 或旧 PostgreSQL，同批导出的历史对象与附件都从本地磁盘读取。
- Git Bridge 已通过标准 Git 客户端、生效的个人令牌及 PostgreSQL 集成测试，验证克隆、推送、拉取在线编辑和即时撤销令牌。并发在线编辑时拒绝覆盖，并保留浏览器已有的文档 ID。
- 项目 MCP 复用同一 Git 令牌，保留原版 33 个工具的入口。文件、新建目录、项目设置、聊天、评论、修订、历史和编译均从 Go 使用同一项目数据与权限。编译输出签名链接有效期为五分钟，使用本地 PostgreSQL、River 和官方 MCP 客户端验证。
- Zotero 和 Mendeley 已接上 Go 主服务。授权换发、个人与群组库、项目权限和 BibTeX 刷新通过本地模拟服务验收，原版 Chrome 已验证授权、群组库选择、导入、刷新和解绑。历史版本回退保留文献来源和导入者。
- 原版项目列表和编辑器从 PostgreSQL 加载当前账号的标签。Chrome 验证了复制项目并保留选中标签，数据库测试覆盖新文件 ID、二进制附件、主文档、编译器及文献刷新权限。
- 远端 Git 同步已接入主服务。回环地址上的真实 Gitea 通过了服务集成，并在原版 Chrome 中验证了 OAuth 授权、文件导入、私有仓库导出、同步分歧及手动合并。未填写 GitHub 站点地址时，授权地址为 https://github.com/login/oauth/authorize，API 地址为 https://api.github.com。GitHub 和 GitLab 的账号与仓库 API 仍通过本地协议模拟。
- Dropbox 原版账户和编辑器面板已通过 Chrome 验证。本地模拟服务覆盖 OAuth、手动同步、签名 webhook、读写角色以及冲突时保留两份内容。
- AI 的 Chat Completions、Responses、编译修复、工具调用续接和账号用量已通过本地模型模拟测试。Chrome 在原版助手面板验证同意、发出消息、读取流式回答和刷新后保留同意状态。
- 原版回收站和多项目 ZIP 通过本地 Chrome 验证。移入与恢复仍按成员分别处理，已确认永久删除的项目保留受限数据，并断开现有协作连接。管理后台的用户、项目列表和详情已用 Chrome 打开，普通账号无法取得页面数据或入口。PostgreSQL 测试验证了 AI 权限与配额、会话撤销、管理审计以及回收站项目的管理员恢复。
- 管理后台已接入模板管理、从项目历史恢复已删除正文、管理员永久清除和按保留期过期。本地 PostgreSQL 验证了管理员权限、恢复后的新文档 ID、审计及图片服务失败后的重试。保留期可按实例配置。
- 原版站点管理页已接入公告、维护模式和断开编辑器。Chrome 与本地 PostgreSQL 验证了公告发布及清除、关闭和重开、管理员重新登录入口，以及两个 Go 进程之间的断开命令。
- 原版 Open Sockets 列表显示当前 Go 进程的入站 HTTP、编辑器 WebSocket 和已接入统计的出站客户端连接数。Chrome 验证列表只包含分组和计数。
- 原版 `/devs` 与 `/docs` 接收 LaTeX 片段、URL 文件和 ZIP，支持指定编译器与主文档。跨站导入在本站确认后创建项目。可选的编辑器链接文件支持来自公开 URL、其他项目文件和编译产物的创建及刷新，刷新时复核源项目权限。旧版 MongoDB 导入已验证这三类链接及 Zotero、Mendeley 的来源数据，已保存的历史修订按源记录保留对应元数据。
- 可选的 `/learn` 复用原版导航、侧栏和文档页面。Go 访问 MediaWiki API 并按页面缓存，过滤远端 HTML 的可执行内容。本地模拟 MediaWiki 验证了路由、页面缺失和回退到缓存，Chrome 验证了原版页面和站内链接。
- 两个固定摘要的 TeX Live 配置已用 Chrome 与实际 gVisor 编译验证。透明 PNG 转成 PDF 后保留透明度及排版宽度。旧版数据导入已用 MongoDB 和 PostgreSQL 验证账户偏好、字典、标签、教程和映射后的分享链接，并在撤销后重跑导入确认链接继续失效。
- TeX Live 2025.1 与 2026.1 已在同一 gVisor 沙箱中编译同一份中文文稿。两份日志都出现对应年份和 Fandol，并生成 PDF 与参考文献。
- 本地两个独立 PostgreSQL 测试数据库已通过 `pg_dump` 与 `pg_restore` 验证。恢复后可读取协作状态、历史版本、成员权限、链接元数据、附件及迁移记录。复制本地图片 API 的对象目录和 Git Bridge 的仓库目录后，也验证了私有 PNG 原字节与恢复前推送的 Git 提交。
- `scripts/backup-instance.sh` 与 `scripts/restore-instance.sh` 已在本地已迁移的数据库上验证。源库先写入 41 个 goose 迁移和一条已知用户，再执行备份。备份目录包含 `database.dump`、图片对象、Git Bridge 目录和 `source-identity`。脚本拒绝恢复到源库。恢复到另一个空库后，用户显示名和 goose 版本 41 一致，图片对象和 Git 仓库的核对通过。记录在 `/tmp/syntrofic-operator-backup-restore.log`。
- 本地发布由 scripts/build-release.sh 生成目录，并由 scripts/verify-release.sh 按 manifest.json 核对每个产物的 SHA-256。目录内是 syntrofic-tex、frontend.tar.gz、source.tar.gz 和 manifest.json。docs/deploy.md 写明接受发布包、解压前端、迁移、健康检查和回滚。回滚时先恢复这次迁移前的数据库、图片对象目录和 Git Bridge 目录，再换回上一份二进制与前端。
- serve 在设置 SYNTROFIC_TEX_SOURCE_ARCHIVE 后提供 /legal/source 和 /source.tar.gz。前者说明对 Ayakaleaf Pro pro-v6.3.4 的修改，后者返回这一修订的对应源码。归档内的 REVISION 必须与二进制修订号一致，否则 serve 退出。未设置该变量时，这两个地址返回 404。
- GitHub、GitLab、Zotero、Mendeley 和 Dropbox 还没有可上线的 OAuth 客户端密钥。Casdoor 生产入口未配置。RackNerd 的正式复制仍未执行。

## 编辑器 Python 运行路径

产品编辑器的 Run 使用服务端 CPython。主服务和 worker 都设置 `SYNTROFIC_TEX_ENABLE_PYTHON=true` 后，页面元数据 `syntroficPythonRunner` 为真。此时 `PythonRunner` 构造 `ServerPythonClient`。客户端请求 `POST /project/{id}/python`，JSON 正文只有已保存文档的 `documentId`。River worker 在断网 gVisor 里执行 `python3`。未设置 `SYNTROFIC_TEX_PYTHON_IMAGE` 时，镜像是代码里的 Jupyter SciPy 镜像。已验收的兼容镜像要通过这个变量传入。`pythonDuration` 当前是 45 秒。标准输出、标准错误和结果以 NDJSON 返回。生成文件按编号下载，再经原版上传入口确认。

`syntroficPythonRunner` 为假时，编辑器使用上游 `PyodideWorkerClient` 和 `pyodide.worker.ts`。Worker 在用户浏览器里加载 Pyodide，并把项目正文写入 `/project/`。这条路径保留上游编辑器的浏览器运行行为，供与上游面板对照。

`prototypes/python-browser` 是浏览器 Pyodide 探针。产品编辑器的 Run 使用服务端 CPython。探针用 chromedp 打开隔离的 Chromium，在 Web Worker 里加载 Pyodide 0.29.3。样例检查 `js`、`Uint8Array`、`pyodide.ffi`、顶层 `await`、同源 `fetch`、`pyodide.http.pyfetch` 和本地 wheel。成功时 `globalThis.probe` 的 `value` 为 `true`，标准输出包含 `worker-host: ok`，虚拟文件为 `asset from Go\n`。夹具页面由该 Go 进程内嵌。运行时文件从 `-assets` 目录按路径提供。

`TestPinnedPythonRunner` 的子测试 `browser modules unavailable` 锁定默认运行时。它需要 `SYNTROFIC_TEX_TEST_DOCKER_SOCKET` 指向本机 runsc。导入 `js`、`pyodide.ffi`、`pyodide.http` 和 `micropip` 时，结果状态为 failure，`errorType` 为 `ModuleNotFoundError`。标准错误要有 `js ModuleNotFoundError`、`pyodide.ffi ModuleNotFoundError`、`pyodide.http ModuleNotFoundError` 和 `micropip ModuleNotFoundError`。另一行是 `Only packages in this Python runtime are available. Runtime package installation is unavailable.` 同时设置 `SYNTROFIC_TEX_CHROME` 和 `SYNTROFIC_TEX_FRONTEND_DIR` 时，`TestProductPythonRunner` 在原版面板上点击 Run。该请求进入上面的服务端 API。

### 换成 Chromium 执行器前要完成的条件

这些条件属于以后的 Chromium 执行器。产品编辑器的 Run 使用服务端 CPython。

1. 把单次运行时限改为 120 秒。探针默认 45 秒。gVisor 验收中，45 秒的第一次运行到期，带 `-timeout 120s` 的运行通过。产品代码里的 `pythonDuration` 当前是 45 秒。
2. 把当次项目快照挂进浏览器文件系统。生成文件继续走运行 API 的编号下载和原版上传确认。探针的浏览器文件系统里只有夹具、样例和 `-assets` 中的运行时。
3. 由产品进程提供已校验的 Pyodide 0.29.3 运行时。至少包含 `pyodide.mjs`、`pyodide.asm.js`、`pyodide.asm.wasm`、`pyodide-lock.json` 和 `python_stdlib.zip`。npm 包 `pyodide@0.29.3` 的 SHA-256 为 `924f3167d6bf5e553bda392615eaa82edd82a9cffc32a1cc49853a926b148c5c`。
4. 在断网 gVisor 中启动 Chromium。外层已是 runsc 时使用 `-inside-gvisor`，并关闭 Chromium 嵌套沙箱。探针与运行时放在同一只读挂载。验收浏览器是 Debian Bookworm 的 `chromium-headless-shell` `156.0.8078.114-1~deb12u1`。
5. 把 `globalThis.probe` 映射到现有 NDJSON 事件和编号文件。`ServerPythonClient` 继续只提交 `documentId`。
6. 默认镜像继续通过 `browser modules unavailable`。四个导入在默认路径上得到 `ModuleNotFoundError`。

## 实施与验收

| 阶段 | 交付 | 验收 |
| --- | --- | --- |
| 1. 本地验证协作和沙箱 | CodeMirror 接 Go/Wasm 的双浏览器原型。用固定 TeX Live 镜像在 gVisor 下编译典型中文论文。 | 双端同时编辑同一段、中文及 emoji、撤销和重连后内容一致。记录 Wasm 体积及输入延迟。跑通 CJK 字体、参考文献和 SyncTeX。检查并发、超时、资源限制以及任务之间的文件与网络隔离，并记录编译耗时。 |
| 2. 建立 Go 主服务 | Casdoor 登录、项目与成员权限、文件树、ZIP 导入导出、正文保存、PostgreSQL 迁移。 | 第三方登录和邮箱密码账号各自归属正确。编辑、只读、邀请撤销和断线重连遵守项目权限。进程重启后恢复已确认更新。代表性上游项目导入导出后保留路径和原文件内容。 |
| 3. 打通编辑与编译 | 版本快照、River 队列、Go 编译进程和 PDF.js 预览。 | 最新确认编辑能进入指定快照，同一任务重试读取同一版文件。并发编译、任务取消、编译进程重启后，产物与项目、修订和权限一致。能从编辑区定位到 PDF，也能从 PDF 定位回源码。 |
| 4. 补齐上游功能和迁移 | 按清单迁移项目历史、批注、修订追踪、模板和集成。Git、文献管理、Pandoc、Python、AI 等各自走功能验收。 | 用带有历史、批注和权限的上游样本对照验证。明确可迁移的数据范围，并记录差异与回退手段。Pandoc、Python 等执行类功能复用编译隔离边界。 |
| 5. 发布 | 可复现的构建产物、数据备份恢复验证、部署和回滚手册。 | 所有构建、测试和隔离验收在本地完成。RackNerd 仅接收验收通过的正式发布包。对外入口和品牌遵循 Syntrofic 约定。依 AGPL-3.0 第 13 条向网络用户提供所运行版本的对应源码，并保留上游许可和署名。 [上游许可证](https://github.com/ayaka-notes/ayakaleaf-pro/blob/pro-v6.3.4/LICENSE) |

阶段 1 的测试结论用于锁定依赖版本。若 ygo 的浏览器桥接或并发行为未通过验收，先在同一组用例下评估 Re:Earth ygo 的 Go/Wasm 兼容性，保留 Go 协作逻辑这一约束。若 gVisor 对目标 TeX 工具链存在无法解决的兼容问题，则在具备硬件虚拟化的环境验证 Kata Containers。两项替换均复用同一套业务接口与验收样本。 [Re:Earth ygo](https://github.com/reearth/ygo) · [Kata 硬件要求](https://katacontainers.io/software/)
