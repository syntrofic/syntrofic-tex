# Syntrofic TeX V2 架构二次深度收敛与治理设计方案（Unified DB Ownership / IAM Policy / Domain Consolidation）

> **调研基准**：Commit `f8adacc014`（Phase 1–6 一期重构完成后），基于全仓静态扫描、`go list -json`、`syntrofic_tex` 73 张 PostgreSQL 表归属审计及 `scripts/` 发布脚本约束核查。
> **核心原则**：**零数据库 Schema 破坏性迁移**、**100% 保持上游 Ayakaleaf Pro (`pro-v6.3.4`) 协议/状态码兼容**、**严守 WASM 零后端依赖与发布脚本固定路径红线**。

---

## 1. 现状实测诊断与设计目标

对当前 `backend/`（`43` 个 Go 包、`223` 个生产 `.go` 文件 / `48,555` LOC、`124` 个测试文件 / `20,396` LOC、`145` 条内部包依赖边）完成全量审计后，确认当前仍有四大结构性痛点：

### 1.1 实测问题清单

1. **数据库 SQL 越界访问严重（`27 / 43` 个包直接写 SQL）**：
   - `syntrofic_tex.users` 被 **12 个包**直接读写；`projects` 被 **9 个包**访问；`project_members` 被 **7 个包**查询；`project_entries` 被 **6 个包**直接操作。
   - [admin](file:///Users/fengyuchen/Desktop/tex/backend/internal/admin/projects.go) 单包跨界手写 **22 张业务表** SQL（在 [features.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/admin/features.go#L172-L240) 中封禁用户或修改配额时直接 `DELETE` `sessions`、`dropbox_accounts`、`remote_git_credentials`、`reference_accounts`、`git_access_tokens`；在 `admin/projects.go` 直接递归查询 `project_entries`）。
   - 各包各自重复定义了 **9 套私有 DB 接口**（`accountfeatures.Queryer`、`collaboration.updateQueries`、`tracked.Queryer`、`dropboxsync.dbExecutor` / `dbQueryer`、`postgres.AuditExecutor`、`projects.legacyQueryer`、`remotesync.execSQL` / `querySQL`）及 **6 处重复 `pgconn.PgError` 解析**。
2. **权限与配额体系割裂为 7 套实现**：
   - 会话/OIDC/CSRF/访客上下文在 [auth](file:///Users/fengyuchen/Desktop/tex/backend/internal/auth/http.go)（`802` LOC）；
   - Git Bridge & MCP PAT 在 [gitaccess](file:///Users/fengyuchen/Desktop/tex/backend/internal/gitaccess/access.go)（`300` LOC）；
   - 12 项功能开关与编译超时配额在 [accountfeatures](file:///Users/fengyuchen/Desktop/tex/backend/internal/accountfeatures/features.go)（`185` LOC）；
   - 项目级 RBAC、历史成员、分享链接、匿名访客在 [access.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/projects/access.go) 及各包散落的 `project_membership_active` / `project_legacy_members` SQL；
   - 站点管理员 `IsAdmin` 在 [admin](file:///Users/fengyuchen/Desktop/tex/backend/internal/admin/service.go#L72-L74)；
   - 模板管理员名单在 [product.go](file:///Users/fengyuchen/Desktop/tex/backend/cmd/syntrofic-tex/product.go#L356-L360) 中手动拼接环境变量传入；
   - AI 功能开关与 Token 额度在 [workbench](file:///Users/fengyuchen/Desktop/tex/backend/internal/workbench/service.go)（`user_ai_access`、`user_ai_usage`）。
3. **协同审阅域与辅助域过度碎片化 + 18 个反向回调 Setter**：
   - 协同与审阅域拆成 7 个包（`collaboration`、`annotations`、`tracked`、`reviewhistory`、`anchors`、`textops`、`chat`，生产代码共 `3,767` LOC），跨包共享 `document_updates`、`review_threads`、`review_changes`，不得不在 [product.go](file:///Users/fengyuchen/Desktop/tex/backend/cmd/syntrofic-tex/product.go) 引入 **18 个 `SetXxx` / `ConfigureXxx` 回调胶水**（如 `SetNotifier`、`ConfigureTreeEvents`、`SetReview`、`SetTrackedChanges`）。
   - `notifications`（`381` LOC）实质仅服务于项目通知与集成提醒，却单独建包并跨界查询 `project_membership_active`。
   - `internal/compilejobs` 内部仍有 `19` 个生产 `.go` 文件（含大量 `47–139` 行微文件）。
4. **HTTP 请求校验与入口路由泄漏**：
   - 虽然 [json.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/httpapp/json.go) 已提供 `ReadJSON`，但因缺少 `DisallowUnknownFields` 严格模式和泛型返回，全仓仍有 **29 个文件**手写 `http.MaxBytesReader + DisallowUnknownFields + io.EOF`；
   - [messages.go](file:///Users/fengyuchen/Desktop/tex/backend/cmd/syntrofic-tex/messages.go) 在 `package main` 内直接实现了 `/user/features`、`/system/features`、`/system/messages` 等业务 Handler 并直接查询 DB。

### 1.2 量化目标

| 指标 | 当前基线 (`f8adacc014`) | V2 目标状态 | 变化 |
| --- | ---: | ---: | --- |
| 总 Go 包数 (`go list ./...`) | `43`（`39 internal + 4 cmd`） | **`31`**（`27 internal + 4 cmd`） | **-27.9%（-12 包）** |
| 内部包间依赖边 (`internal -> internal`) | `145` | **`~90`** | **~ -38%** |
| 跨包直接操作他人核心表的 SQL 数 | 12 包查 `users` / 22 表在 `admin` | **`0`（73 张表 100% 单包唯一归属）** | **彻底清零** |
| `cmd/syntrofic-tex` 胶水装配代码 | `1,210` LOC / 18 Setter | **`~750` LOC / 0 跨业务双向回调** | **-38%** |
| 重复 HTTP 解码与样板净减量 | — | **净减 `2,500–3,500` 行** | 零性能损耗 |
| 数据库迁移变更 | `00050`, `00051` | **`0` 新增迁移** | 存量库零风险 |

---

## 2. 四大核心支柱架构设计

### 支柱一：数据库治理体系 —— 统一 `internal/postgres` 底座 + 73 表唯一宿主制

> [!IMPORTANT]
> **为何否定“全仓唯一巨型 `internal/dal` 上帝包”？**
> 1. **内聚状态机破坏**：例如 `collaboration` 提交 Yjs CRDT 增量、压缩 `document_updates`、通过 `SET LOCAL syntrofic_tex.changed_entry_id` 触发历史快照、同时更新 `review_changes` 锚点必须在**同一 `*sql.Tx`** 内原子联动；拆成无血 `dal.UpdateEntry()` + 领域状态机只会把逻辑撕裂。
> 2. **循环与膨胀风险**：全仓 73 张表 CRUD 全部塞入一个包会形成 `15,000+` 行的巨型上帝包，且被迫耦合所有领域的 DTO。
> **正确解法**：**`internal/postgres` 统一 SQL 执行底座 + 73 张 PostgreSQL 表严格单一宿主包归属（Table Ownership）**。任何包不得跨界写 SQL 读写非本包所属的表，跨域读取或变更只能通过宿主包的强类型方法或在事务中传入 `*sql.Tx` 协同完成。

#### 2.1.1 扩展 `internal/postgres` 引擎底座

合并全仓 9 套私有 DB 接口及 `integrations` 的事务级/会话级锁，对外统一提供：

```go
package postgres

// DBTX 统一 *sql.DB 与 *sql.Tx，淘汰全仓所有私有 Queryer / execSQL / dbExecutor 接口。
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func WithTx[T any](ctx context.Context, db *sql.DB, fn func(*sql.Tx) (T, error)) (T, error)
func ExecTx(ctx context.Context, db *sql.DB, fn func(*sql.Tx) error) error
func WithReadTx[T any](ctx context.Context, db *sql.DB, fn func(*sql.Tx) (T, error)) (T, error)

// 会话级与事务级 PostgreSQL Advisory Lock（统一 hashtextextended 调用）。
func AcquireAdvisoryLock(ctx context.Context, db *sql.DB, key string, seed int64) (func(), error)
func AcquireAdvisoryTxLock(ctx context.Context, tx *sql.Tx, key string, seed int64) error

// 事务局部变量设置（如 syntrofic_tex.changed_entry_id、历史操作元信息）。
func SetLocal(ctx context.Context, tx *sql.Tx, key, value string) error

// 统一 PostgreSQL SQLSTATE 错误分类，取代各包散落的 *pgconn.PgError 强转。
func PgCode(err error) string
func IsUniqueViolation(err error) bool
func IsForeignKeyViolation(err error) bool
```

同时由 `internal/postgres` 唯一持有 `admin_audit_entries`（`RecordAudit` + 新增 `ListAuditEntries` 供 `admin` 分页查询）。

#### 2.1.2 `syntrofic_tex` 73 张表严格唯一宿主归属矩阵

| 唯一宿主包 | 表数量 | 所属全部 PostgreSQL 表名（合计 73 张，100% 覆盖） | 跨域协作规范 |
| --- | ---: | --- | --- |
| `internal/postgres` | 1 | `admin_audit_entries` | 提供 `RecordAudit` / `ListAuditEntries` |
| `internal/siteops` | 3 | `site_editor_state`, `site_editor_disconnects`, `system_messages` | `admin` / `realtime` 通过服务接口读写维护开关与系统消息 |
| `internal/iam` | 7 | `users`, `sessions`, `login_flows`, `git_access_tokens`, `account_feature_overrides`, `user_preferences`, `user_tutorials` | 提供 `Principal` 鉴权、`LockActiveUserTx`、`LookupProfiles`、`EffectiveFeatures*`、`SuspendUserTx` |
| `internal/projects` | 18 | `projects`, `project_members`, `project_legacy_members`, `project_access_requests`, `project_guest_grants`, `project_invites`, `project_mail_limits`, `project_sharing_links`, `project_legacy_links`, `project_entries`, `project_attachments`, `blobs`, `project_image_retirements`, `project_tags`, `project_tag_members`, `git_project_heads`, `notifications`, `project_notification_preferences` | 唯一入口 `AuthorizeActionTx`；所有项目树修改、批量 `ApplyTreePatchTx`（含历史恢复与同步落盘）与管理端只读统计方法均封装在 `projects` 内 |
| `internal/collab` | 9 | `document_updates`, `review_threads`, `review_messages`, `review_changes`, `review_tracking_settings`, `history_review_documents`, `history_review_ranges`, `project_chat_messages`, `project_chat_send_limits` | 统一 CRDT/追踪/评论/聊天存储，调用 `projects.AuthorizeActionTx` 与 `iam.LookupProfiles` |
| `internal/history` | 4 | `history_revisions`, `history_entries`, `history_labels`, `legacy_history_authors` | 恢复快照时通过 `projects.RestoreTreeTx` 写树，不再直写 `project_entries` |
| `internal/realtime` | 2 | `realtime_cluster_events`, `realtime_tickets` | 维护模式检查走 `siteops`，成员/项目状态走 `projects` |
| `internal/compilejobs` | 8 | `compile_builds`, `compile_artifacts`, `compile_auxiliaries`, `document_conversions`, `document_conversion_limits`, `python_runs`, `python_run_files`, `python_run_output` | 成员校验与归属走 `projects.AuthorizeActionTx`；用户写锁走 `iam.LockActiveUserTx` |
| `internal/remotesync` | 3 | `remote_git_authorizations`, `remote_git_credentials`, `remote_git_projects` | 注册 `CredentialRevoker` 给 `iam`（用户封禁/禁用 Git 同步时同事务撤销） |
| `internal/dropboxsync` | 6 | `dropbox_accounts`, `dropbox_flash`, `dropbox_flows`, `dropbox_jobs`, `dropbox_manual_sync`, `dropbox_projects` | 项目读写与 trash 移交 `projects` 服务方法；注册 `CredentialRevoker` 给 `iam` |
| `internal/references` | 3 | `reference_accounts`, `reference_oauth_requests`, `linked_file_limits` | 通过 `iam.LockActiveUserTx` 锁用户；注册 `CredentialRevoker` 给 `iam` |
| `internal/templates` | 2 | `templates`, `template_image_refs` | 管理端列表与增删改通过 `templates` 暴露给 `admin` |
| `internal/openin` | 2 | `open_in_resumes`, `open_in_limits` | — |
| `internal/workbench` | 2 | `user_ai_access`, `user_ai_usage` | AI 权限与额度读写封装在 `workbench` 暴露给 `admin` |
| `internal/projectmcp` | 1 | `project_mcp_limits` | — |
| `cmd/.../legacyimport` | 2 | `legacy_account_imports`, `legacy_project_imports` | 仅限离线导入 CLI 工具使用 |

---

### 支柱二：独立统一权限与配额体系（`internal/iam` + `projects.AuthorizeActionTx`）

为防止循环依赖（`iam` 不依赖 `projects`），权限体系采用严格的**两层无环职责划分**：

#### Layer 1：`internal/iam` —— 统一主体识别、站点权限与账户配额策略

整合 `auth` + `gitaccess` + `accountfeatures` + `preferences` + `messages.go` 中的 `/user/features` 与 `/system/features`：

```go
package iam

type AuthMethod uint8

const (
	AuthAnonymous AuthMethod = iota
	AuthSession
	AuthPAT
	AuthProjectGuest
)

type Principal struct {
	UserID         string
	Email          string
	FirstName      string
	LastName       string
	Method         AuthMethod
	GuestProjectID string
	GuestRole      string
	CSRFToken      string
	SessionHash    []byte
	ClientIP       string
	IsSiteAdmin    bool
	IsTemplateMgr  bool
}

// 身份与站点策略守卫
func FromContext(ctx context.Context) (Principal, bool)
func RequireSignedIn(ctx context.Context) (Principal, error)
func RequireSiteAdmin(ctx context.Context) (Principal, error)
func RequireTemplateManager(ctx context.Context) (Principal, error)

// 跨包复用的用户锁定与基础信息读取（消除 12 包查 users）
func LockActiveUserTx(ctx context.Context, tx *sql.Tx, userID string) error
func LookupProfiles(ctx context.Context, q postgres.DBTX, userIDs []string) (map[string]UserProfile, error)

// 配额与封禁（同事务调用已注册外部凭证撤销钩子，消除 admin 跨表删 token）
type CredentialRevoker func(ctx context.Context, tx *sql.Tx, userID string, patch FeatureOverrides) error
func (s *Service) RegisterCredentialRevoker(fn CredentialRevoker)
func (s *Service) SuspendUserTx(ctx context.Context, tx *sql.Tx, userID string, suspended bool) (changed bool, err error)
func (s *Service) EffectiveFeaturesForUser(ctx context.Context, q postgres.DBTX, userID string, defaultTimeout int) (EffectiveFeatures, error)
func (s *Service) EffectiveFeaturesForOwner(ctx context.Context, q postgres.DBTX, ownerID string, defaultTimeout int) (EffectiveFeatures, error)
```

- **站点管理员 & 模板管理员收口**：站点管理员 ID 列表与模板管理员 ID 列表在 `iam.Config` 一次性解析校验（`objectid.Valid`），彻底消除 `product.go` 中拼接字符串传给 `templates` 的做法，并同时供 `admin`、`templates`、`projectmcp` 共享 `Principal.IsSiteAdmin` / `IsTemplateMgr`。

#### Layer 2：`projects.AuthorizeActionTx` —— 统一项目级动作鉴权、成员锁与功能开关门禁

在 [access.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/projects/access.go) 现有 `AuthorizeProjectTx` 基础上升级为**面向业务动作（Action-Based）的策略守卫**：

```go
package projects

type Action uint8

const (
	ActionView Action = iota
	ActionCompile
	ActionEditContent
	ActionReview         // 批注评论/解决（严禁 legacy member，按上游语义返回 404/403）
	ActionTrackChanges   // 修订追踪（联动检查 owner TrackChanges 开关）
	ActionChat           // 项目聊天（严禁 legacy member 返回 403）
	ActionViewHistory    // 历史查看（联动检查 owner Versioning 开关）
	ActionRestoreHistory // 历史恢复
	ActionManageSettings
	ActionManageSharing
	ActionDeleteProject
)

type AccessGrant struct {
	ProjectID             string
	OwnerID               string
	Role                  string // owner / readAndWrite / readOnly
	RestrictedTokenMember bool
	Features              iam.EffectiveFeatures
}

func (s *Service) AuthorizeActionTx(
	ctx context.Context,
	tx *sql.Tx,
	actor iam.Principal,
	projectID string,
	action Action,
	lock ProjectLock,
) (AccessGrant, error)
```

**收益**：
- 一举取代分散在 `compilejobs`、`dropboxsync`、`history`、`collab`（原 `annotations`+`chat`+`collaboration`）、`notifications` 中的全部手写 `project_membership_active` / `project_legacy_members` 查询；
- 按 `Action` 自动应用精确的角色要求（如只读拦截 vs 可写）、历史遗留成员错误码（保持原 `404` / `403` 上游协议完全一致）、`deleted_at IS NULL` 与行锁粒度（`ProjectNoLock` / `ProjectShareLock` / `ProjectWriteLock`），并一步带出项目拥有者的配额特征（`Features`）。

---

### 支柱三：公共基础设施扩充（`internal/kernel` + 统一 `internal/httpapp`）

1. **零依赖核心包 `internal/kernel`（合并 `objectid` + `pathutil` + `secretbox` + 进程内事件总线）**：
   - 将当前 3 个极小叶包（`28L + 50L + 59L = 137 LOC`）与强类型事件契约 `EventBus` 整合为 `internal/kernel`（也可保留子包别名过渡，零业务依赖）：
     ```go
     type ProjectEventSink interface {
         PublishProjectEvent(ctx context.Context, projectID, event string, args ...any)
         PublishReviewEvent(ctx context.Context, projectID, event string, args ...any)
         PublishMembership(ctx context.Context, projectID string)
         PublishTrackedChanges(ctx context.Context, projectID, documentID string, tracked any) error
     }
     type UserNotifier interface {
         Notify(ctx context.Context, userID, key, projectID string, data map[string]any) error
     }
     ```
   - 由 `projects`、`collab`、`history`、`dropboxsync`、`realtime` 面向接口组合，彻底消灭 `product.go` 中散落的 `SetNotifier`、`ConfigureTreeEvents`、`SetReview` 等回调胶水。
2. **统一 HTTP 网关 `internal/httpapp`（并入 `connstats` + `sourceoffer` + 泛型严谨编解码与错误映射）**：
   - 合并只服务于 HTTP 接入层与外联统计的 `connstats`（`159` LOC）和 `sourceoffer`（`301` LOC）进 `internal/httpapp`。
   - 提供标准泛型 JSON 工具与领域错误状态码映射：
     ```go
     func DecodeJSONStrict[T any](w http.ResponseWriter, r *http.Request, maxBytes int64) (T, error) // DisallowUnknownFields + EOF 校验
     func RespondError(w http.ResponseWriter, err error) // 映射 kernel/domain 标准错误至 400/401/403/404/409/413/429/500
     ```
   - 逐步替换全仓 29 个文件中的手写 `MaxBytesReader + Decode + trailing EOF` 样板。

---

### 支柱四：限界上下文模块合并与大包内部收敛（`43 -> 31` 包）

| 重组动作 | 原包与体量 | 目标包 / 文件布局 | 核心结构收益 |
| --- | --- | --- | --- |
| **WASM 纯净叶包提取** | `collaboration/anchors` (98L) + `collaboration/textops` (113L) | **`internal/crdt`** (`anchors.go`, `textops.go`) | 保证 `cmd/editor-wasm` 零服务端/DB 依赖且二进制最小 |
| **协同与审阅域合流** | `collaboration` (1261L) + `annotations` (1350L) + `collaboration/tracked` (458L) + `collaboration/reviewhistory` (231L) + `chat` (456L) | **`internal/collab`** (8 文件：`store.go`, `external.go`, `tracked.go`, `threads.go`, `review_http.go`, `review_tools.go`, `review_history.go`, `chat.go`) | 5 包变 1 包，消解 `document_updates` / `review_threads` / `review_changes` 三角依赖与双向 `SetReview`/`SetTrackedChanges` |
| **身份/权限/偏好合流** | `auth` (802L) + `gitaccess` (300L) + `accountfeatures` (185L) + `preferences` (484L) + `cmd/syntrofic-tex/messages.go` 特征路由 | **`internal/iam`** (`principal.go`, `oidc.go`, `sessions.go`, `pat.go`, `features.go`, `preferences.go`, `http.go`) | 4 包合并，统一认证 + 配额 + 用户上下文 |
| **通知并入项目域** | `internal/notifications` (381L) | **`internal/projects/notifications.go`** | 消除 `notifications` 跨包查 `project_membership_active` 及 `projects.SetNotifier` 注入 |
| **HTTP 基础支撑合流** | `connstats` (159L) + `sourceoffer` (301L) + `httpapp` (260L) | **`internal/httpapp`** | 入口少 2 个基础包，HTTP 连接统计、开源校验、CSRF、严格 JSON 一体化 |
| **零依赖微包收口** | `objectid` (28L) + `pathutil` (50L) + `secretbox` (59L) | **`internal/kernel`** | 统一零依赖通用安全与标识工具 |
| **编译调度文件整理** | `internal/compilejobs` (19 个生产 `.go`) | **`internal/compilejobs`** (8 文件：`compilejobs.go`, `store.go`, `artifacts.go`, `http.go`, `synctex.go`, `wordcount.go`, `conversion.go`, `python.go`) | 将 `blobs/notify/tools/worker/auxiliary/sync/template/mcp` 等微小碎片收敛至核心文件 |
| **外部 OAuth/同步收口** | `remotesync` / `dropboxsync` / `references` | 维持 3 个协议适配器（接入 `iam`、`postgres.DBTX`、`kernel`），并统一实现 `integrations.LinkRegistry`（供 `admin` 只读查询连接状态与 `iam` 封禁吊销） | 消除 `admin` 直接 SQL 查询 `dropbox_accounts` / `remote_git_credentials` / `reference_accounts` |
| **入口层去胶水** | `cmd/syntrofic-tex/messages.go` 业务 SQL | `/user/features`、`/system/features` 迁入 `iam`；`/system/messages` 迁入 `siteops` | `cmd/syntrofic-tex` 退回到纯粹的进程引导、信号处理与组件装配 |

---

## 3. 目标四层单向依赖架构图

```mermaid
flowchart TD
    subgraph L4["L4 接入与装配层"]
        App["cmd/syntrofic-tex (纯启动装配)"]
        ImpCLI["cmd/syntrofic-tex-import (+ legacyimport)"]
        WASM["cmd/editor-wasm (浏览器 WASM)"]
        Web["internal/webpages (纯模板渲染, 0 DB)"]
        MCP["internal/projectmcp (MCP 协议 + project_mcp_limits)"]
        Admin["internal/admin (调用域接口/只读视图, 0 跨界 SQL)"]
    end

    subgraph L3["L3 业务协同与扩展能力层"]
        Collab["internal/collab (CRDT+追踪+批注+审阅历史+聊天)"]
        RT["internal/realtime (Socket.IO Hub + 单机快路径)"]
        Hist["internal/history (历史演进, 经由 projects 恢复树)"]
        Compile["internal/compilejobs (8 文件: 调度/CAS产物/SyncTeX/WordCount/Python/Pandoc)"]
        TexExec["internal/texexec (gVisor 粘性会话沙箱池)"]
        Sync["remotesync / dropboxsync / references (+ internal/integrations)"]
        AI["internal/workbench (AI 对话与报错修复)"]
        Tpl["internal/templates & internal/openin"]
    end

    subgraph L2["L2 核心领域与统一策略层"]
        Projects["internal/projects (18 张 project/blob/notification 表 + AuthorizeActionTx + applyTreePatchTx)"]
        IAM["internal/iam (统一 Principal / Session / PAT / 7 张用户与配额表 + 吊销钩子)"]
        SiteOps["internal/siteops (维护模式 / 运行状态 / 系统公告)"]
        GitBridge["internal/gitbridge (纯 Git 协议引擎)"]
    end

    subgraph L1["L1 公共基础设施底座 (零业务耦合)"]
        PG["internal/postgres (DBTX / WithTx / AdvisoryLock / PG错误码 / Audit)"]
        HTTP["internal/httpapp (CSRF / DecodeJSONStrict / 错误映射 / ConnStats / SourceOffer)"]
        Blob["internal/blobstore (Sharded CAS)"]
        CRDT["internal/crdt (纯 Go Anchors + TextOps)"]
        Prof["internal/texprofiles & internal/remotefiles"]
        Kernel["internal/kernel (ObjectID / PathUtil / SecretBox / EventBus)"]
        Build["internal/buildinfo (发布脚本锚定路径)"]
    end

    App --> Admin & MCP & Web & Collab & RT & Hist & Compile & TexExec & Sync & AI & Tpl & Projects & IAM & SiteOps & GitBridge
    ImpCLI --> Projects & Collab & Hist & IAM & Blob & PG
    WASM --> CRDT

    Admin --> Projects & IAM & SiteOps & History & Collab & Compile & AI & Tpl & Sync & HTTP & PG
    MCP --> Projects & IAM & Collab & Hist & Compile & SiteOps & Kernel
    Web --> Projects & IAM & Tpl & Prof & HTTP

    Collab --> Projects & IAM & CRDT & PG & HTTP & Kernel
    RT --> Collab & Projects & IAM & SiteOps & Kernel
    Hist --> Projects & IAM & Collab & PG & HTTP & Kernel
    Compile --> Projects & IAM & Blob & PG & HTTP & Prof & Kernel
    TexExec --> Compile & Projects & Prof & Kernel
    Sync --> Projects & IAM & GitBridge & PG & HTTP & Prof & Kernel
    AI --> Projects & IAM & PG & HTTP & Prof
    Tpl --> Projects & IAM & PG & HTTP & Kernel

    Projects --> IAM & GitBridge & Blob & PG & HTTP & Prof & Kernel
    IAM --> PG & HTTP & Kernel
    SiteOps --> PG & HTTP
    GitBridge --> Kernel
    PG --> Kernel
    HTTP --> Kernel
```

---

## 4. 分阶段落地方案（6 个独立可验证 Phase）

### Phase 1：L1 公共底座收口（零行为改变）
- [x] **1.1** 新建 `internal/kernel`（合并 `objectid`、`pathutil`、`secretbox` 及 `EventBus` 接口定义）；更新全仓引用后删除原 3 个微小叶包。
- [x] **1.2** 增强 `internal/postgres`：新增 `DBTX`、`SetLocal`、`PgCode`/`IsUniqueViolation`/`IsForeignKeyViolation`、`ListAuditEntries`，并将 `integrations.AcquireAdvisoryLock` 收归 `postgres`；删去 9 个包内私有的 `Queryer`/`execSQL`/`dbExecutor` 重复接口。
- [x] **1.3** 将 `connstats` 与 `sourceoffer` 迁入 `internal/httpapp`（注意保持 `/source.tar.gz` 与连接统计测试全部通过），在 `httpapp/json.go` 新增泛型 `DecodeJSONStrict[T]` 与统一 `RespondError`，先覆盖迁移 `internal/admin`、`internal/compilejobs`、`internal/workbench` 与 `internal/references` 的 HTTP 解码样板。

### Phase 2：构建统一权限与配额中心 `internal/iam`
- [x] **2.1** 创建 `internal/iam`，按职责合并 `auth`、`gitaccess`、`accountfeatures`、`preferences`，定义统一 `Principal` 中间件上下文（兼容 Cookie Session、Git/MCP PAT、ProjectGuest）。
- [x] **2.2** 将 `cmd/syntrofic-tex/messages.go` 中的 `/user/features`、`/system/features` 迁入 `iam`，`/system/messages` 迁入 `siteops`，并将站点管理员 / 模板管理员校验收归 `iam`。
- [x] **2.3** 实现 `iam.LockActiveUserTx`、`iam.LookupProfiles`（批量消除 `annotations`/`chat`/`history` 对 `syntrofic_tex.users` 的直查）、`iam.SuspendUserTx` 与 `CredentialRevoker` 注册机制。

### Phase 3：项目域统一策略守卫 `AuthorizeActionTx` 与通知内聚
- [x] **3.1** 将 `internal/notifications` 并入 `internal/projects/notifications.go`，移除 `projects.SetNotifier`、`dropbox.SetNotifier` 及跨包 `project_membership_active` 查询。
- [x] **3.2** 在 `internal/projects/access.go` 实现完整动作守卫 `AuthorizeActionTx(ctx, tx, actor, projectID, action, lock)`，逐个替换 `compilejobs`、`dropboxsync`、`history`、`collab` 中剩余的手写成员/历史成员/封禁 SQL，保持各自 401/403/404 响应码 100% 一致。

### Phase 4：WASM 纯净提取 `internal/crdt` 与协同审阅域大合并 `internal/collab`
- [ ] **4.1** 提取 `collaboration/anchors` + `collaboration/textops` -> `internal/crdt`，更新 `cmd/editor-wasm` 引用并跑通 `GOOS=js GOARCH=wasm go vet ./cmd/editor-wasm`。
- [ ] **4.2** 合并 `collaboration` + `annotations` + `collaboration/tracked` + `collaboration/reviewhistory` + `chat` 为高内聚的 **`internal/collab`**（8 个核心源码文件），消除 `SetReview` / `SetTrackedChanges` 双向注入及跨 3 包的 `document_updates` / `review_threads` / `review_changes` 读写。

### Phase 5：表归属清零收官与 `compilejobs` 文件收敛
- [ ] **5.1** 重构 `internal/admin`（消除全仓最后的 22 表跨界直连 SQL）：
  - 用户列表/详情/封禁/改配额调用 `iam` 与 `projects` 聚合统计接口；
  - 项目列表/详情/文件树检查/操作调用 `projects` 只读/管理方法；
  - 模板/AI/外部集成状态通过各自服务暴露的只读汇总方法查询。
- [ ] **5.2** 让 `history/restore.go` 通过 `projects.RestoreTreeTx` 恢复文档/文件树（复用 `applyTreePatchTx`），彻底消除 `history` 对 `project_entries`/`projects` 的直写。
- [ ] **5.3** 整理 `internal/compilejobs` 的 19 个生产文件合并为 8 个高内聚文件，并用 `httpapp.DecodeJSONStrict` 收口剩余 HTTP 包的请求解码。

### Phase 6：装配瘦身、全量 `-race` 与架构文档同步
- [ ] **6.1** 清理 `cmd/syntrofic-tex/product.go` 中冗余回调与函数闭包（保留纯粹初始化顺序与路由挂载）。
- [ ] **6.2** 全量检查脚本确认：
  - `go list ./...` 包数收敛至 ~`31`；
  - `syntrofic_tex.*` 表名正则扫描确认除唯一宿主包与离线 `legacyimport` 外无跨包业务 SQL；
  - 全量 31 包通过本地 PG 17.2 `go test -race -cover -count=1 ./...`、`GOOS=js GOARCH=wasm go vet ./cmd/editor-wasm`、Linux amd64 交叉编译及 Contabo 实机冒烟测试；
  - 更新 [architecture.md](file:///Users/fengyuchen/Desktop/tex/docs/architecture.md)（新包图、四层表归属矩阵与 Cycle 9 演进指标）。

---

## 5. 审计发现的不可违背工程与发布红线（Hard Invariants）

1. **发布脚本与源码合规校验写死的固定文件路径（严禁移动或重命名）**：
   - [buildinfo.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/buildinfo/buildinfo.go)：被 [archive-source.sh](file:///Users/fengyuchen/Desktop/tex/scripts/archive-source.sh#L160)、[build-release.sh](file:///Users/fengyuchen/Desktop/tex/scripts/build-release.sh#L83) `-ldflags -X .../internal/buildinfo.Revision=...` 以及 `sourceoffer` 单测硬编码引用，**必须独立保留原路径**；
   - [catalog.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texprofiles/catalog.go) (`DefaultImage`)、[pandoc.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/pandoc.go) (`PandocImage`)、[python.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/python.go) (`PythonImage`)：被 [build-release.sh](file:///Users/fengyuchen/Desktop/tex/scripts/build-release.sh#L49-L51) 通过文件路径 + 常量名解析提取镜像清单，**不得改包名、文件名或常量名**；
   - [main.go](file:///Users/fengyuchen/Desktop/tex/backend/cmd/syntrofic-tex/main.go) 与 `backend/frontend/build.sh`：被 `archive-source.sh` 与 `build-release.sh` 硬编码依赖。
2. **`cmd/editor-wasm` 纯净边界**：`internal/crdt` 不允许引入 `database/sql`、`net/http` 或服务端配置，保证浏览器 WASM 正常构建。
3. **`internal/webpages` 零数据库依赖边界**：`webpages` 继续保持 0 DB import，只通过注入只读查询函数获取页面所需数据。
4. **安全与兼容性红线**：所有 HTTP 路径、错误码（含遗留成员 `403`/`404` 语义区分）、Socket.IO 事件帧、MCP 33 工具、Git Smart HTTP、`runsc` 沙箱隔离策略及 `PLAN.md` 均保持原样，不执行 `git push` 或触碰生产服务器。
