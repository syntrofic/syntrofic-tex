# Syntrofic TeX 上游一致性修复计划

> 更新日期：2026-12-13  
> 基准对照：上游 Ayakaleaf Pro `pro-v6.3.4`（`71ca3ee`）+ 上游 `server-pro` 最新提交 `ab56277` ↔ 本地 `HEAD` `be83c8c922`

---

## 范围说明（有意设计差异，不纳入本修复计划）

以下差异属于 [PLAN.md](../PLAN.md) 既定架构选型，不作为功能缺陷修复：

1. **统一身份认证（Casdoor OIDC）**：本地密码注册/登录、LDAP、SAML、激活邮件、副邮箱、reCAPTCHA、Launchpad 统一由 Casdoor OIDC 接管；个人姓名/邮箱/机构字段在本地为只读。
2. **编辑器 Python 运行路径**：默认使用服务端 gVisor CPython 3.13 沙箱执行（45s 时限、断网、支持挂载项目二进制文件，不含 `js`/`pyodide.*` 等浏览器模块），上游浏览器 Pyodide 仅保留作为对照路径。
3. **深色模式 SCSS 修复**：本地已修复 `.website-redesign` 复合选择器及固定浅色变量导致的深色样式失效问题，并独立向上游 `ayaka-notes/ayakaleaf-pro` 提交 Issue 与 PR。

---

## 总览清单

| 阶段 | 编号 | 事项 | 状态 |
| --- | --- | --- | --- |
| **P0** | P0-1 | 防止清理项目时误删模板库仍引用的 S3 图片 | - [x] |
| **P0** | P0-2 | 补全根路径 `GET /{$}` 路由，消除首页与 Logo 404 | - [x] |
| **P0** | P0-3 | 修复 `POST /logout` 登出后自动重登死循环并补全 `GET /logout` | - [x] |
| **P0** | P0-4 | 修复编辑器 PDF 独立标签页（Detach）404 及 `ol-detachRole` 注入 | - [x] |
| **P0** | P0-5 | 修复 River `RescueStuckJobsAfter` 短于编译超时 | - [x] |
| **P0** | P0-6 | 修复前端元信息与模板接线（`ol-wikiEnabled`、`ol-ownerHasSharingUpdates`、`canDisplayProjectUrlLookup`） | - [x] |
| **P0** | P0-7 | 修复模板库站点管理员权限及详情页 Admin 菜单显示 | - [x] |
| **P0** | P0-8 | 修复 S3 图片存储 SigV4 路径前缀 Bug、错误日志静默与 20MB/50MiB 体积上限不一致 | - [x] |
| **P1** | P1-1 | 修复 Dropbox 双端冲突死循环与 Token 失效不自动解绑 | - [x] |
| **P1** | P1-2 | 修复 MCP 访客权限、`update_settings({})` 越权、维护模式拦截与下载限流 | - [x] |
| **P1** | P1-3 | 修复 Error Assistant 大文件无行号截断与 `validateSuggestion` 校验过严 | - [x] |
| **P1** | P1-4 | 远端 Git / Dropbox 禁用后保留解绑路由并改善自建 Git 兼容 | - [x] |
| **P1** | P1-5 | 文献库重连响应对齐与 Open in Overleaf `/docs` 边界修复 | - [x] |
| **P2** | P2-1 | 管理后台补齐剩余 9 项按用户功能开关并接入 `/system/features` 与编辑器 | - [x] |
| **P2** | P2-2 | 补全审计日志、IP 记录与 `connstats` 出站追踪 | - [x] |
| **P2** | P2-3 | 修复匿名分享访客只读/协作能力缺口 | - [x] |
| **P2** | P2-4 | AI Workbench 细节打磨（`WEB_SEARCH_MAX_RESULTS`、压缩摘要、换行与 SSE 检测） | - [x] |
| **P2** | P2-5 | 补齐杂项上游兼容与最新上游小修复 | - [x] |
| **P2** | P2-6 | 同步 S3 图片存储相关的备份/恢复脚本与运维文档 | - [x] |
| **P3** | P3-1 | 站内通知系统（`/notifications` 与项目通知偏好） | - [x] |
| **P3** | P3-2 | 管理后台增强他人项目管理与离职用户项目批量转移 | - [x] |
| **P3** | P3-3 | 编译产物白名单扩展（`.idx`/`.gls`/`.bcf` 等）与受控 `latexmkrc` 评估 | - [x] |
| **P3** | P3-4 | Git Bridge 首次克隆历史标签回放与 IdP 封禁校验 | - [x] |
| **P3** | P3-5 | 实时协作多实例水平扩展（解除单进程内存限制） | - [x] |

---

## Phase 0（P0 — 上线阻断 / 数据安全 / 核心入口缺陷）

### P0-1 防止清理项目时误删模板库引用的 S3 图片
- **涉及文件**：
  - `backend/internal/projects/trash_expiry.go`（`retireProjectImage`, L146-185）
  - `backend/internal/templates/gallery.go`、`backend/internal/templates/publish.go`
  - `backend/internal/admin/templates.go`
  - `backend/internal/postgres/migrations/`（新增迁移）
- **根因**：`retireProjectImage` 仅查询 `syntrofic_tex.project_attachments` 与 `syntrofic_tex.history_entries` 判断对象是否仍被使用，未检查 `syntrofic_tex.templates.source_snapshot` 中的 `image.ObjectID` 引用。当带图项目发布为公开模板且原项目被永久清除后，后台清理任务会删除 S3 中的图片对象，导致 `GET /template/{id}/zip` 与从模板新建项目（`CreateFromTemplate`）失败。
- **修复方案**：
  1. 新增 PostgreSQL 迁移，创建引用表 `syntrofic_tex.template_image_refs (template_id, version, image_object_id)` 并建索引，同时在迁移中扫描现有 `syntrofic_tex.templates.source_snapshot`（gzip JSON）回填存量引用。
  2. 在 `templates/publish.go`（发布新模板、覆盖更新版本、作者删除模板）及 `admin/templates.go`（管理员删除模板）的同一数据库事务内维护 `template_image_refs`；模板版本被覆盖或删除时将不再被引用的图片 ID 推入 `project_image_retirements`。
  3. 更新 `retireProjectImage` 的 `EXISTS` 查询，追加 `UNION ALL SELECT 1 FROM syntrofic_tex.template_image_refs WHERE image_object_id=$1`。
- **验收标准**：新增 PostgreSQL 集成测试：创建含图片项目并发布模板 → 永久删除原项目并执行 `retireProjectImage` → 断言 S3 图片对象仍存在且 `GET /template/{id}/zip` 与 `CreateFromTemplate` 正常；再删除该模板并执行 `retireProjectImage` → 断言 S3 对象被清理。

### P0-2 补全根路径 `GET /{$}` 路由
- **涉及文件**：
  - `backend/internal/webpages/project_dashboard_routes.go`（或 `backend/cmd/syntrofic-tex/product.go`）
  - `backend/internal/siteops/maintenance.go`（L61）
- **根因**：导航栏 Logo 与页脚均链接至 `href="/"`，且 `siteops/maintenance.go` 特判了 `r.URL.Path == "/"`，但路由器未注册 `GET /` 或 `GET /{$}`（`webpages/invitations.go` 的 `GET /{legacyToken}` 在 Go 1.22+ `ServeMux` 中不匹配空路径），导致访问根域名返回 404。
- **修复方案**：在 `webpages` 中注册 `GET /{$}`：已登录用户 `302` 重定向至 `/project`，未登录用户 `302` 重定向至 `/login`（保留 `siteops.Guard` 对 `/` 的维护模式放行行为）。
- **验收标准**：补充 HTTP 测试覆盖已登录访问 `/`、未登录访问 `/` 及维护模式下访问 `/` 的响应码与 `Location`。

### P0-3 修复 `POST /logout` 登出后自动重新登录死循环，并补全 `GET /logout`
- **涉及文件**：
  - `backend/internal/auth/oidc.go`（L65-89）
  - `backend/internal/auth/http.go`（L67, L161-200）
- **根因**：`POST /logout` 仅清除本地会话并默认 `303` 重定向至 `/login`，而 `/login` 会立刻跳转 Casdoor OIDC 授权端点；若 Casdoor 会话仍有效，用户会静默重新登录。同时上游支持的 `GET /logout` 未实现。
- **修复方案**：
  1. 在 OIDC discovery 解析时读取可选的 `end_session_endpoint`（并通过 `parseProviderURL` 校验）。
  2. 登录态如保留 `id_token`（或最小化的 `id_token_hint`）及配置允许的 `post_logout_redirect_uri`（指向已登出提示页），在 `POST /logout` 清除本地会话后优先跳转到 OIDC `end_session_endpoint` 执行 RP-Initiated Logout。
  3. 若未发现 `end_session_endpoint`（或未提供重定向目标），默认跳转到静态/独立已登出提示页（提供重新登录按钮），不再默认跳回 `/login`。
  4. 注册 `GET /logout` 渲染带 CSRF 令牌的登出确认页或执行安全引导（不在 GET 中直接变更会话状态）。
- **验收标准**：OIDC 模拟测试验证本地会话撤销、CSRF 拦截、存在 `end_session_endpoint` 时的登出重定向，以及无 `end_session_endpoint` 时不发生自动重登循环。

### P0-4 修复编辑器 PDF 独立标签页（Detach）404
- **涉及文件**：
  - `backend/internal/webpages/editor.go`（L47）
  - `backend/internal/webpages/project_dashboard_routes.go`（L17-25）
  - `backend/frontend/render-project-list.cjs`（L316-376）
- **根因**：Go 仅注册了 `GET /project/{projectID}`，点击「在新标签页打开 PDF」跳转 `/project/{id}/detached` 或刷新 `/project/{id}/detacher` 时会落入 `GET /project/{section}/{id}` 并返回 404；同时前端构建也未注入 `ol-detachRole` meta 标签。
- **修复方案**：
  1. 在 `editor.go` 中抽取出共享的编辑器渲染处理函数，同时注册 `GET /project/{projectID}`、`GET /project/{projectID}/detacher` 与 `GET /project/{projectID}/detached`（覆盖已登录成员与匿名链接访客）。
  2. 在 `pageData` 中增加 `DetachRole`（`""` / `"detacher"` / `"detached"`），并在 `render-project-list.cjs` 中将 `detachRole` 占位符注入 `<meta name="ol-detachRole" ...>`。
- **验收标准**：HTTP 测试验证三个路由在成员与访客权限下的状态码和 `ol-detachRole` 输出；前端重构后通过浏览器验证 Detach 模式正常预览 PDF。

### P0-5 修复 River `RescueStuckJobsAfter` 短于编译超时
- **涉及文件**：
  - `backend/internal/compilejobs/compilejobs.go`（L196-202）
  - `backend/internal/compilejobs/worker.go`（L21-23）
- **根因**：`compilejobs.go:201` 将 `RescueStuckJobsAfter` 硬编码为 `3 * time.Minute`，而默认 `180s` 编译时限对应的 `compileWorker.Timeout` 为 `4 * time.Minute`（配置更大时限后更长），会导致长耗时编译在正常执行期间被 River 误判为卡死并重复派发。
- **修复方案**：根据当前 worker 配置的所有作业超时最大值（`compileWorker`、Pandoc、Python）动态计算 `RescueStuckJobsAfter = maxWorkerTimeout + 2*time.Minute`（且不低于 `5 * time.Minute`）。
- **验收标准**：单元测试覆盖默认 `180s` 与自定义（如 `600s`）`SYNTROFIC_TEX_COMPILE_TIMEOUT_SECONDS`，断言 `RescueStuckJobsAfter > compileWorkerTimeout`。

### P0-6 修复前端元信息与模板接线缺陷
- **涉及文件**：
  - `backend/frontend/render-project-list.cjs`（L232, L254-255, L316-376）
  - `services/web/app/views/layout-react.pug`（L13）
  - `backend/internal/webpages/editor.go`
- **根因与修复方案**：
  1. **`ol-wikiEnabled` 恒为 `false`**：`render-project-list.cjs` 未注入 `settings.proxyLearn`，导致编辑器内 Help 下拉、菜单栏和错误提示均隐藏 `/learn` 入口。需将 `settings.proxyLearn` 占位替换为 `{{ if .WikiEnabled }}true{{ else }}false{{ end }}`。
  2. **`ol-ownerHasSharingUpdates` 未注入**：`render-project-list.cjs` 遗漏 `ownerHasSharingUpdates`，导致只读成员工具栏的「申请编辑权限」按钮恒返回 `null`。需按项目是否开启分享更新/链接权限注入 `{{ if .Project.SharingLinksEnabled }}true{{ else }}false{{ end }}`。
  3. **邀请页页脚复核确认无需改动**：已复核 `services/web/frontend/js/shared/components/footer/footer.tsx`，`Footer` 组件会在 `props.showThinFooter` 为真时直接渲染 `<ThinFooter />`，因此 `layout-react.pug` 在已设置 `showThinFooter: true` 的页面不会渲染 `fat-footer-react`，刻意保持 `layout-react.pug` 不动。
  4. **Admin 导航栏缺少项目检索入口**：`render-project-list.cjs` 替换了 `canDisplayAdminMenu`，未替换 `canDisplayProjectUrlLookup`，需同步放开以显示 `/admin/project` 入口。
- **验收标准**：重新执行 `./backend/frontend/build.sh`，在 `webpages` 单元测试中校验输出 HTML 的 meta 值、页脚 DOM 与 Admin 菜单 JSON 字段。

### P0-7 修复模板库站点管理员权限及详情页 Admin 菜单
- **涉及文件**：
  - `backend/internal/templates/gallery.go`（L117-120）
  - `backend/cmd/syntrofic-tex/product.go`（L208-215）
  - `backend/frontend/render-project-list.cjs`（L464）
- **根因**：`templates.Service.CanManage` 只校验 `SYNTROFIC_TEX_TEMPLATE_MANAGER_IDS`，未纳入 `SYNTROFIC_TEX_ADMIN_USER_IDS`（上游两者皆授权）；同时 `template-details.gohtml` 在构建期硬编码了 `canDisplayAdminMenu: false`。
- **修复方案**：将 `SYNTROFIC_TEX_ADMIN_USER_IDS` 与 `SYNTROFIC_TEX_TEMPLATE_MANAGER_IDS` 取并集判断 `CanManage`；移除 `render-project-list.cjs:464` 的硬编码 `false` 覆盖。
- **验收标准**：单元测试与 HTTP 测试验证仅在 `SYNTROFIC_TEX_ADMIN_USER_IDS` 中的管理员可在 `/templates` 发布、编辑、删除模板并在 `/template/{id}` 看到 Admin 菜单。

### P0-8 修复 S3 图片存储 SigV4 路径前缀 Bug、日志静默与体积上限不一致
- **涉及文件**：
  - `backend/internal/projects/image_store_s3.go`（L48-164）
  - `backend/internal/projects/image_store.go`（L11）
- **根因**：
  1. `newS3Backend` 允许 `endpoint` 带非空 `base.Path`，但 `do()` 计算 SigV4 规范 URI 时仅签入 `path`（`/<bucket>/<prefix><id>`），实际请求却发送 `s.endpoint + path`（含 `base.Path`），带路径前缀的 S3 端点必然签名校验失败。
  2. `put`/`get`/`delete` 遇到非预期 HTTP 状态码或传输错误时直接返回 `ErrImageStoreUnavailable`，不打印任何 `slog` 诊断信息，难以排查 403/404/TLS 错误。
  3. `maxImageBytes = 20_000_000`（20 MB），与上传接口和 `ExposedSettings.maxUploadSize` 宣称的 `50 MiB` 不一致。
- **修复方案**：
  1. 在 `newS3Backend` 中保留规范化 `basePath := strings.TrimRight(base.EscapedPath(), "/")`，并在 `do()` 中以 `canonicalPath := basePath + path` 同时用于 SigV4 签名与请求路径（或明确拒绝带路径前缀的 endpoint 并在启动时报错）。
  2. 失败路径增加脱敏结构化日志（记录 HTTP 方法、对象前缀/长度、状态码及截断后的响应体片段，不记录密钥）。
  3. 统一图片大小上限至 50 MiB（或在前后端明确提示限制并同步 `maxImageBytes`）。
- **验收标准**：新增 `backend/internal/projects/image_store_s3_test.go` 单元测试覆盖带路径前缀 S3 端点的 SigV4 验签、异常状态码日志输出及 20~50 MiB 边界用例。

---

## Phase 1（P1 — 第三方同步 / AI / MCP 关键功能修复）

### P1-1 修复 Dropbox 双端冲突死循环与 Token 失效不自动解绑
- **涉及文件**：`backend/internal/dropboxsync/sync.go`（L242-243）、`queue.go`（L148-152）、`provider.go`（L61-63）、`http.go`（L192-194）
- **问题与方案**：
  1. 同文件双端修改目前返回 `errFilesConflict` 并每分钟重试一次，导致 `/user/tpds/queues` 持续返回 503。应参照上游行为在 Dropbox 侧创建冲突副本（或标记冲突已记录并停止无意义高频重试，写入用户可感知的 flash/状态提示）。
  2. Dropbox 刷新 Token 返回 `invalid_grant` / 401 时应触发自动解绑并停止重试，避免死循环。
  3. 评估并补齐项目重命名与 Dropbox 文件夹重命名的双向同步。

### P1-2 修复 MCP 权限、维护模式拦截与下载限流
- **涉及文件**：`backend/internal/projectmcp/compile.go`（L70-72, L163-167）、`project.go`（L61-63）、`backend/cmd/syntrofic-tex/product.go`（L307-318）
- **问题与方案**：
  1. 允许受限只读链接访客调用 `get_output_file_link` 及对应下载路由（与上游 `canUserReadProject` 对齐）。
  2. `update_settings` 在处理空对象 `{}` 前必须先校验写权限，避免只读成员返回成功假象；同时校验 `spellCheckLanguage` 在允许语言列表内。
  3. 将 `projectmcp` 纳入 `siteOperations.Guard` 维护模式拦截范围。
  4. 为 `GET /project/{projectID}/mcp/download/{token}` 增加限流（对齐上游 1000/hr）。

### P1-3 修复 Error Assistant 大文件无行号截断与建议校验过严
- **涉及文件**：`backend/internal/errorassistant/errorassistant.go`（L141-144, L216-257）
- **问题与方案**：
  1. 当 `len(lines) > 500` 且 `entry.Line == 0`（未提供行号）时，按上游逻辑发送全文（受 `maxPromptSource` 限制），而非只截第 `1..61` 行；省略未提供的 `Line: 0` / `Column: 0` 字段。
  2. 放宽 `validateSuggestion`，保留可跨文件或行号轻度偏移的有效 `propose_fix` 建议，交由前端 `findEdit()` 定位应用，而非在服务端静默丢弃。
  3. 配额查询出错时与 `workbench/http.go` 一致采用 fail-open，避免 DB 瞬时异常阻断正常请求。

### P1-4 远端 Git / Dropbox 禁用后保留解绑路由并改善自建 Git 兼容
- **涉及文件**：`backend/cmd/syntrofic-tex/product_integrations.go`（L43-45）、`backend/internal/dropboxsync/service.go`（L54-56）、`backend/internal/remotesync/{service,sync,http}.go`
- **问题与方案**：
  1. 当管理员关闭某个远端 Git 提供方或 Dropbox 凭据后，仍保持 `POST .../unlink` 与 `DELETE /project/{id}/{provider}-sync` 路由可用，以便用户清理存量绑定。
  2. 为自建内网 GitLab / Gitea 增加显式配置开关允许非回环 `http://` 与出站代理环境变量（`HTTP_PROXY` / `SYNTROFIC_TEX_*_PROXY_URL`）。
  3. 为 OAuth 绑定回调补充 settings 成功提示；针对受保护分支评估提供方 API PR/MR 自动合并回退路径。

### P1-5 文献库重连响应对齐与 Open in Overleaf `/docs` 边界修复
- **涉及文件**：`backend/internal/references/http.go`（L210-233, L291-318）、`backend/internal/remotefiles/fetch.go`（L24-63）、`backend/internal/openin/{params,service}.go`
- **问题与方案**：
  1. `references` 在上游返回 403 需重新授权时返回 `400 {"relink": true}`，遇到上游 429 返回 `429 {"message": "rate_limited"}`；为 `POST /project/{id}/references/indexAll` 增加限流。
  2. `remotefiles.Fetch` 尊重 `HTTP_PROXY`/`HTTPS_PROXY` 环境变量并支持可配置域名白名单（`allowedResources`）；允许标准 `2xx` 响应码。
  3. 放宽 `POST /docs` 的 `application/x-www-form-urlencoded` 请求体限制（当前 2 MiB 会截断较大 base64 `data:` ZIP），并在配置信任反代时基于真实客户端 IP 计算匿名 `/docs` 限流。

---

## Phase 2（P2 — 管理后台完整度、审计日志、访客体验、杂项兼容与运维文档）

### P2-1 管理后台补齐剩余 9 项按用户功能开关并接入 `/system/features` 与编辑器
- **涉及文件**：`backend/internal/accountfeatures/`、`backend/internal/admin/features.go`、`backend/cmd/syntrofic-tex/messages.go`、`backend/frontend/render-project-list.cjs`、`services/web/modules/admin-tools/frontend/js/admin-user/tabs/features-tab.tsx`
- **内容**：补齐 `collaborators`（协作者人数上限）、`symbolPalette`、`gitBridge`、`dropbox`（关闭时联动解绑）、`github`、`gitlab`、`gitea`、`zotero`、`mendeley` 的持久化与管理端控制；让 `GET /system/features` 与编辑器 `symbolPaletteAvailable` 按当前用户生效。

### P2-2 补全审计日志、IP 记录与 `connstats` 出站追踪
- **涉及文件**：`backend/internal/admin/{audit,users}.go`、`backend/internal/auth/sessions.go`、`workbench/http.go`、`errorassistant/errorassistant.go`、`templates/publish.go`、`gitaccess/access.go`、`remotesync/`、`dropboxsync/`、`references/`、`connstats/connstats.go`
- **内容**：补充记录 `ai-quota-breach`、模板库 `publish-template`/`edit-template`/`delete-template`、Git PAT 增删、第三方集成绑定/解绑审计事件；在会话、用户详情与审计日志中记录脱敏/受信任 IP；将 AI 网关与远端 Git HTTP 客户端纳入 `connstats`。

### P2-3 修复匿名分享访客只读/协作能力缺口
- **涉及文件**：`backend/internal/history/http.go`（L59）、`backend/internal/annotations/http.go`（L57）、`backend/internal/projects/http.go`（L67）、`backend/internal/webpages/`
- **内容**：允许只读/可编辑匿名访客读取 `/blob/{hash}`、`/latest/history`、`/changes`（恢复访客端全文检索）及 `/threads`/`/ranges`（与已开启的访客修订追踪匹配）；补齐 `/project/{id}/sharing-updates` 同意路由；使匿名访客调用 `/clone` 按上游返回 `{ redir: '/register' }`（或跳转到 `/login`）。

### P2-4 AI Workbench 细节打磨
- **涉及文件**：`backend/cmd/syntrofic-tex/product_ai.go`、`backend/internal/workbench/{compaction,messages,server_tools}.go`
- **内容**：接入 `SYNTROFIC_TEX_AI_WEB_SEARCH_MAX_RESULTS`；改进历史轮次工具输出压缩（保留路径/行号/来源结构化摘要而非硬截 JSON）；保留 `web_fetch` 块级元素换行；`search_docs` 支持按响应体前缀（`data: ` / `{`）自动识别 SSE；对齐多轮对话中历史 `web_search`/`web_fetch` 的输出格式。

### P2-5 补齐杂项上游兼容与最新上游小修复
- **涉及文件**：`backend/internal/compilejobs/`、`backend/internal/projects/http.go`、`backend/internal/webpages/editor.go`、`backend/internal/collaboration/store.go`、`backend/internal/realtime/service.go`、`backend/frontend/render-project-list.cjs`、`services/web/modules/admin-tools/`
- **内容**：
  1. 实现 `GET /project/{projectID}/output/cached/output.overleaf.json`（避免前端每次先 404 再回退编译）。
  2. 为 `GET /Project/{projectID}` 与 `/Project/{projectID}/archive` 补齐大写路径兼容。
  3. 按需提供 `GET /user/features` 与 `GET /user/personal_info`。
  4. 在实时协作 `writeMaterialized` 校验 `max_doc_length`；允许 `clientTracking.updatePosition` 接收空/`null` 的 `doc_id`。
  5. 使 `ExposedSettings.siteUrl` 动态反映运行期 `SYNTROFIC_TEX_PUBLIC_URL`（而非构建期 `http://localhost`）。
  6. 同步上游最新无关架构冲突的小修复：`2d6ceaa`（管理后台宽屏铺满 CSS）并核对 `694d510`（前端构建流程中的 locale patches 应用）。

### P2-6 同步 S3 图片存储相关的备份/恢复脚本与文档
- **涉及文件**：`scripts/backup-instance.sh`、`scripts/restore-instance.sh`、`scripts/instance-backup-lib.sh`、`docs/deploy.md`、`backend/README.md`、`PLAN.md`、`backend/internal/projects/{image_store,template_projects}.go`
- **内容**：PR #2/#3/#4 已将图片从 `image-service` 迁至 path-style S3（`s3lite`），但上述脚本与文档仍保留 `<image-object-directory>` 本地目录参数和「内部图片服务」过时描述。需更新脚本支持/指引 S3 对象存储备份校验，并清理所有过时文档与注释。

---

## Phase 3（P3 — 架构与可选增强，按需排期）

- **P3-1 站内通知系统**：迁移 `GET/DELETE /notifications` 与项目级通知偏好，替代当前空数组占位（用于站内邀请与 Dropbox 同步异常提醒）。
- **P3-2 管理后台增强他人项目管理**：按需放开管理员查看/导出他人项目与离职账号一键批量转移项目能力。
- **P3-3 编译产物白名单扩展与受控 `latexmkrc`**：补充 `.idx`/`.ind`/`.ilg`/`.gls`/`.glo`/`.glg`/`.bcf`/`.run.xml`/`.acn`/`.acr`/`.alg`/`.fls`/`.toc`/`.lof`/`.lot`/`.out` 在「Other logs and files」中的只读查看与预热缓存；为防范不可信用户 `latexmkrc` 执行任意 Perl 代码，`compile.sh` 明确保持 `-norc -no-shell-escape` 安全策略。
- **P3-4 Git Bridge 历史标签提交回放与 IdP 封禁校验**：首次克隆时重放历史带标签快照，并增加管理员侧本地禁用态阻断 PAT 访问。
- **P3-5 实时协作多实例水平扩展**：将 `backend/internal/realtime` 内存中的房间广播与 WebSocket 握手票据迁至 PostgreSQL `LISTEN/NOTIFY` 或 Redis Pub/Sub，解除单实例部署限制。

---

## 推荐实施顺序与验证命令

### 建议 PR 拆分
1. **PR-A（S3 安全与可靠性）**：P0-1 + P0-8
2. **PR-B（入口与认证闭环）**：P0-2 + P0-3
3. **PR-C（前端接线、Detach 与模板权限）**：P0-4 + P0-6 + P0-7
4. **PR-D（River 编译恢复窗口）**：P0-5
5. **PR-E ~ PR-G（Phase 1 集成修复）**：按 Dropbox / MCP / Error Assistant / Remote Git & References 拆批合入
6. **PR-H ~ PR-J（Phase 2 管理后台、访客、杂项与文档脚本）**

### 统一本地验收命令
```sh
# 1. Go 单元测试与竞态检查
cd backend && go test -race ./...

# 2. 重建前端静态资源与 Go HTML 模板
./backend/frontend/build.sh

# 3. 完整本地 PostgreSQL + Chrome + gVisor 集成测试（按 backend/README.md 注入各测试库环境变量）
cd backend && go test -race ./...

# 4. 可复现发布包构建与 SHA-256 校验
./scripts/build-release.sh && ./scripts/verify-release.sh
```
