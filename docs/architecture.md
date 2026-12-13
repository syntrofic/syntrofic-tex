# Syntrofic TeX 后端架构与模块化演进全景图

> 本文档基于实际代码结构与 `go list` 静态依赖图生成，并在每个重构周期同步更新与提交，用于指导模块解耦、消除重复样板代码、收口跨模块共享表访问并保持 100% 行为一致性。

---

## 1. 系统分层与请求拓扑图

```mermaid
flowchart TD
    Browser["浏览器前端 (services/web + editor.wasm + Socket.IO)"]
    CLI["Git CLI / AI MCP 客户端"]

    subgraph Edge["HTTP 接入与全局中间件链"]
        Health["httpapp.NewHandler (/healthz, /readyz, /source-offer)"]
        GuestMW["projects.GuestMiddleware (匿名分享 Token 解析)"]
        AuthMW["auth.Middleware (Casdoor OIDC Session & ClientIP)"]
        CSRF["httpapp.ProtectSessionWrites (CSRF 校验)"]
        Maint["siteops.Guard (维护模式阻断与提示页)"]
    end

    subgraph Entrypoints["组合根与进程入口"]
        MainSrv["cmd/syntrofic-tex (serve / all 单进程合并 / worker / migrate)"]
        Importer["cmd/syntrofic-tex-import (MongoDB/历史迁移 CLI)"]
        Wasm["cmd/editor-wasm (前端 Ygo CRDT 编译目标)"]
    end

    subgraph Domain["业务领域模块"]
        Web["表现层: webpages (Options 配置), preferences, notifications, learn, openin"]
        RT["实时与协作: realtime, collaboration, textops, tracked, anchors, annotations, chat, reviewhistory"]
        Core["核心项目域: projects (7736行), imagestore (S3/目录/内存), templates, history, accountfeatures"]
        Compile["编译沙箱: compilejobs, texexec, texprofiles"]
        AdminOps["管理与运维: admin, siteops, sourceoffer, connstats"]
        SharedLeaf["基础原语叶包: objectid, secretbox, httpapp, remotefiles, buildinfo"]
        Integ["外部集成与网关: projectmcp, errorassistant, workbench, gitbridge, gitaccess, dropboxsync, remotesync, references"]
    end

    subgraph Infra["持久化与外部依赖"]
        PG["PostgreSQL 17 (50 Migrations + River Queue + LISTEN/NOTIFY + Outbox + 有界连接池)"]
        S3["S3 / s3lite (私有项目原图与模板图片)"]
        OIDC["Casdoor OIDC IdP"]
        Sandbox["gVisor Docker (TeX Live / Pandoc / Python)"]
        ExtAPI["Dropbox / GitHub / GitLab / Gitea / Zotero / Mendeley / AI Gateway / Remote URL"]
    end

    Browser --> Health
    CLI --> Health
    Health --> Maint --> CSRF --> AuthMW --> GuestMW --> MainSrv
    MainSrv --> Web & RT & Core & Compile & AdminOps & Integ & SharedLeaf
    Importer --> Core & Infra
    RT --> PG
    Core --> PG & S3
    Compile --> PG & Sandbox
    AuthMW --> OIDC
    Integ --> ExtAPI & PG
```

---

## 2. 内部 Go 包全量依赖图（最终态：`43` 包，171 条内部依赖边，11 个零内部依赖叶包）

```mermaid
flowchart LR
    subgraph AppRoot["应用组合根（productApp 分阶段装配）"]
        cmd_srv["cmd/syntrofic-tex (initCore -> initIntegrations -> initEditorAndCompile -> initAdminAndTemplates -> initWebPages -> startWorkers)"]
        cmd_imp["cmd/syntrofic-tex-import"]
    end

    subgraph Presentation["表现层与个人设置"]
        webpages["internal/webpages"]
        preferences["internal/preferences"]
        notifications["internal/notifications"]
        learn["internal/learn"]
        openin["internal/openin"]
    end

    subgraph RealtimeCollab["实时编辑与协作引擎"]
        realtime["internal/realtime"]
        collab["internal/collaboration"]
        textops["internal/collaboration/textops"]
        tracked["internal/collaboration/tracked"]
        anchors["internal/collaboration/anchors"]
        annotations["internal/annotations"]
        chat["internal/chat"]
        reviewhist["internal/reviewhistory"]
    end

    subgraph ProjectCore["核心项目与历史域"]
        projects["internal/projects (36 files, 7736 lines)"]
        history["internal/history"]
        templates["internal/templates"]
        accfeat["internal/accountfeatures"]
    end

    subgraph CompileExec["编译调度与沙箱执行"]
        compilejobs["internal/compilejobs"]
        texexec["internal/texexec"]
        texprofiles["internal/texprofiles"]
    end

    subgraph Integrations["第三方集成、AI 与 MCP"]
        projectmcp["internal/projectmcp"]
        workbench["internal/workbench"]
        errassist["internal/errorassistant"]
        gitbridge["internal/gitbridge"]
        gitaccess["internal/gitaccess"]
        dropboxsync["internal/dropboxsync"]
        remotesync["internal/remotesync"]
        references["internal/references"]
    end

    subgraph OpsShared["运维、认证与共享原语"]
        admin["internal/admin"]
        auth["internal/auth"]
        postgres["internal/postgres"]
        httpapp["internal/httpapp (+JSON/Origin)"]
        imagestore["internal/imagestore (S3/目录/内存叶包)"]
        objectid["internal/objectid (零依赖叶包)"]
        secretbox["internal/secretbox (零依赖叶包)"]
        siteops["internal/siteops"]
        connstats["internal/connstats"]
        sourceoffer["internal/sourceoffer"]
        remotefiles["internal/remotefiles"]
        buildinfo["internal/buildinfo"]
    end

    subgraph OfflineMig["离线迁移"]
        legacyimport["internal/legacyimport"]
    end

    %% 表现层依赖
    webpages --> auth & learn & openin & preferences & projects & templates
    preferences --> auth & httpapp
    notifications --> auth & httpapp & objectid
    learn --> remotefiles
    openin --> auth & httpapp & projects

    %% 实时与协作依赖
    realtime --> annotations & auth & collab & textops & tracked & projects & siteops
    collab --> textops & tracked & projects & reviewhist
    tracked --> anchors & textops
    annotations --> accfeat & auth & collab & anchors & tracked & projects & reviewhist & objectid
    reviewhist --> anchors & tracked
    chat --> auth & objectid & projects

    %% 核心项目与历史依赖
    projects --> accfeat & auth & gitbridge & imagestore & objectid & secretbox & texprofiles
    history --> accfeat & annotations & auth & projects & reviewhist
    templates --> auth & httpapp & objectid & postgres & projects

    %% 编译执行依赖
    compilejobs --> accfeat & auth & httpapp & objectid & projects & texprofiles
    texexec --> compilejobs & projects & texprofiles

    %% 集成与网关依赖
    projectmcp --> annotations & chat & collab & anchors & compilejobs & gitaccess & history & projects
    workbench --> auth & httpapp & postgres & remotefiles
    errassist --> auth & projects
    gitaccess --> accfeat & auth & httpapp & objectid & postgres
    gitbridge --> objectid
    dropboxsync --> accfeat & auth & gitbridge & httpapp & postgres & projects & secretbox
    remotesync --> accfeat & auth & gitbridge & httpapp & objectid & postgres & secretbox
    references --> accfeat & auth & compilejobs & httpapp & postgres & projects & remotefiles & secretbox

    %% 管理与基础依赖
    admin --> accfeat & auth & connstats & history & httpapp & objectid & postgres & projects & siteops & templates & workbench
    auth --> connstats & httpapp
    siteops --> httpapp
    httpapp --> connstats & sourceoffer
    postgres --> objectid

    %% 入口与离线导入
    cmd_srv --> accfeat & admin & annotations & auth & buildinfo & chat & collab & compilejobs & connstats & dropboxsync & errassist & gitaccess & gitbridge & history & httpapp & imagestore & learn & notifications & openin & postgres & preferences & projectmcp & projects & realtime & references & remotefiles & remotesync & siteops & sourceoffer & templates & texexec & texprofiles & webpages & workbench
    cmd_imp --> imagestore & legacyimport & postgres & projects
    legacyimport --> accfeat & anchors & textops & tracked & objectid & preferences & projects
```

---

## 3. 核心运行时调用链路

### 3.1 多实例协同编辑与 `LISTEN/NOTIFY` 扇出链路

```mermaid
sequenceDiagram
    autonumber
    participant C1 as 浏览器 A (副本 1)
    participant RT1 as realtime (副本 1)
    participant Collab as collaboration.Store
    participant PG as PostgreSQL (realtime_tickets + NOTIFY)
    participant RT2 as realtime (副本 2)
    participant C2 as 浏览器 B (副本 2)

    C1->>RT1: GET /socket.io/1/?projectId=...
    RT1->>PG: INSERT syntrofic_tex.realtime_tickets (30s 票据)
    C1->>RT1: WebSocket 握手 /socket.io/1/websocket/{session}
    RT1->>PG: DELETE ... RETURNING 一次性消费票据
    C1->>RT1: 5::: applyOtUpdate / applyWasmUpdate
    RT1->>Collab: CommitTextOperations / CommitEditorUpdate
    Collab->>PG: 持久化 ygo CRDT 状态与版本递增
    RT1-->>C1: 5::: otUpdateApplied (确认)
    RT1->>RT1: 本地同房间其余 Peer 广播 (ot/wasmUpdateApplied)
    RT1->>PG: INSERT realtime_cluster_events & pg_notify('syntrofic_tex_realtime', envelope)
    Note right of PG: 载荷 > 7500B 自动走 Outbox 序号引用，断线重连按序号无损补放
    PG-->>RT2: LISTEN WaitForNotification(payload) / syncClusterOutbox
    RT2->>RT2: 检查 env.Origin != instanceID 后本地房间广播
    RT2-->>C2: 5::: otUpdateApplied / wasmUpdateApplied
```

### 3.2 TeX 异步编译与 S3 私有原图解析链路

```mermaid
sequenceDiagram
    autonumber
    participant UI as 浏览器 / MCP
    participant CJ as compilejobs
    participant Prj as projects + imagestore(S3)
    participant River as River Worker (PostgreSQL)
    participant Exec as texexec (gVisor Sandbox)

    UI->>CJ: POST /project/{id}/compile
    CJ->>Prj: SnapshotForCompile(userID, projectID)
    Prj-->>CJ: 源码 + 图像引用 (零 S3/磁盘预读)
    CJ->>CJ: previewKeyHash 同项目跨用户复用 / 进行中合并(coalesce) / queued 原地替换 + Priority 1..4
    CJ->>River: 插入或复用 compileJob 事务队列
    River->>Exec: Compile(BuildPlan, ResolveImage 惰性回调, AuxiliaryFiles)
    Exec->>Exec: memoryGate 评估 /proc/meminfo MemAvailable + 领取 warm gVisor 待命沙箱
    Exec->>Prj: stdin 流式写 tar 时逐张按需 imagestore.ReadPrivate
    Exec-->>CJ: Docker Unix Socket stdout 流式直解 output.pdf / log / .synctex.gz（零主机中间磁盘）
    CJ->>River: finish 写回 compile_builds / artifacts（按用户所有权隔离）并进程内唤醒 wait()
    UI->>CJ: GET /project/{id}/sync/code|pdf (Go 进程内 EvalSyncTeX 直接求值，零容器)
```

---

## 4. 跨包 PostgreSQL 表耦合热点

当前共有 **75 个** 数据库表/函数被后端代码引用，其中以下热点表被 4 个以上包直接 SQL 读写，形成隐式Schema耦合：

```mermaid
flowchart LR
    subgraph HotTables["高频跨包共享表/函数"]
        T_users["users (12 包直连)"]
        T_projects["projects (11 包直连)"]
        T_members["project_members (10 包直连)"]
        T_legacy_m["project_legacy_members (9 包直连)"]
        T_entries["project_entries (6 包直连)"]
        T_hist["history_revisions / entries (4 包直连)"]
        T_templates["templates / template_image_refs (4 包)"]
        T_audit["admin_audit_entries (admin, postgres, projects)"]
        T_dropbox["dropbox_accounts (admin, dropboxsync)"]
    end

    admin["admin"] --> T_users & T_projects & T_members & T_entries & T_hist & T_templates & T_audit & T_dropbox
    projects["projects"] --> T_users & T_projects & T_members & T_legacy_m & T_entries & T_hist & T_templates & T_audit
    annotations["annotations"] --> T_users & T_projects & T_members & T_entries
    history["history"] --> T_users & T_projects & T_members & T_entries & T_hist
    collab["collaboration"] --> T_projects & T_members & T_entries
    templates["templates"] --> T_projects & T_templates
```

---

## 5. 重构前后量化对比与架构均衡评估

| 指标项 | 重构前基线（`c2165cd661`） | 最终平衡态（Cycle 4） | 改善效果 |
| --- | --- | --- | --- |
| 内部与入口 Go 包总数 | 39 包 | **43 包** | 新增 `objectid`、`secretbox`、`imagestore` 三个零内部依赖叶包（叶包达 **11 个**） |
| `^[0-9a-f]{24}$` ObjectID 校验重复 | 13 处（分布于 12 个包） | **0 处业务重复**（收口于 `objectid`） | 无正则编译开销、校验与生成唯一真源 |
| AES-256-GCM 加密样板代码 | 4 处独立实现 | **1 处统一实现**（`secretbox.Box`） | 字节流格式 100% 兼容且测试覆盖密文一致性 |
| HTTP JSON 编解码 / Origin 校验重复 | 10 处 JSON helper + 多处 Origin | **统一收口至 `internal/httpapp`** | 请求大小限制、错误返回、HTTPS 校验策略完全一致 |
| `internal/projects` 职责与最大文件 | 37 文件 / 7,856 行（`projects.go` 743 行） | **36 文件 / 7,736 行**（`projects.go` 326 + `tree.go` 289 + `snapshot.go` 143） | S3 SigV4 / 目录 / 内存存储彻底剥离至 `internal/imagestore`，并补齐协作者配额、GitBridge 特性门禁与细粒度项目事件锁 |
| 表现层依赖耦合 `internal/webpages` | 13 个 `Set*` 注入方法，依赖 `dropboxsync` | **单结构体 `Configure(webpages.Options)`**，解耦 `dropboxsync` | 以值对象 `DropboxFlash` 解耦集成包，配置显式化、无顺序隐忧 |
| 冗余编译配置边 `-> texprofiles` | 4 处非编译包仅读默认超时常量 | **全部裁剪**（统一读取 `accountfeatures.DefaultCompileTimeout`） | 消除 `admin`、`gitaccess`、`history`、`messages` 对编译镜像目录的无意义耦合 |
| 组合根复杂度 `cmd/syntrofic-tex/product.go` | 367 行单体函数 `newProductWithClients` | **结构化 `productApp`**（7 个清晰装配阶段方法） | 依赖边界与初始化生命周期一目了然，中间件包装链零改动 |

### 架构均衡点说明（为什么在此收敛停止）

1. **高内聚低耦合的分层已成型**：43 个包形成严格的有向无环图（DAG），底部由 11 个零内部依赖叶包（`objectid`、`secretbox`、`imagestore`、`accountfeatures`、`texprofiles`、`connstats`、`sourceoffer`、`remotefiles`、`buildinfo`、`textops`、`anchors`）稳固支撑，上层由 `productApp` 分阶段统一装配与优雅停机（`productHandler.Close()`）。
2. **避免过度抽象（Over-engineering）的边界**：第 4 节所示的多包共享 PostgreSQL 表（`users`、`projects`、`project_members`、`project_entries`）在 Go 单体进程内各自服务于隔离良好的领域事务（ACID、行级锁、`REPEATABLE READ` 快照）。若强行在其上再包一层全局 ORM 或跨模块 Repository，反而会引入额外的跨边界 DTO 转换与事务透传复杂度；当前“领域包自治 SQL + 基础设施叶包共用”正是可读性、性能与可维护性的最佳平衡点。

---

## 6. 迭代演进记录

| 周期 | Commit | 主要变更与指标改善 | 验证状态 |
| --- | --- | --- | --- |
| Baseline | `c2165cd661` | 完成 P0–P3 全量修复并通过本地 PG + Chrome 全量验收（39 包，41,501 非测试行） | `go vet` / `go test -race` 全绿 |
| Cycle 1 | `0c95af810b` | 抽取 `internal/objectid`（收口 13 处 `^[0-9a-f]{24}$` 与多处 12B ID 生成）、`internal/secretbox`（统一 4 处 AES-256-GCM 密盒）、`httpapp.WriteJSON/ReadJSON/PublicOrigin`（收口 10 处 JSON helper 与 Origin 校验）；42 包，41,428 行 | `go vet` / `go build` / `go test -count=1 -race ./...` 全绿 |
| Cycle 2 | `205f0b1aae` | 抽取零内部依赖存储包 `internal/imagestore`（S3 SigV4 / 目录 / 内存实现及环境变量装载，497 行），`internal/projects` 通过兼容别名保持接口无损并拆分 `projects.go`（743→326 行）为 `projects.go` + `tree.go`（289 行）+ `snapshot.go`（143 行）；43 包，7,423 行 | `go vet` / `go build` / `go test -count=1 -race ./...` 全绿 |
| Cycle 3 | `932b3c1343` | 收口 `webpages.Service` 的 12 个 `Set*` 为单结构体 `Configure(webpages.Options)` 并以 `webpages.DropboxFlash` 移除 `webpages → dropboxsync` 依赖；在 `accountfeatures` 提供默认编译超时常量，裁剪 `admin` / `gitaccess` / `history` / `messages` 的 4 条冗余 `texprofiles` 边（内部边降至 162） | `go vet` / `go build` / `go test -count=1 -race ./...` 全绿 |
| Cycle 4 | `5367c12159` | 将 `cmd/syntrofic-tex/product.go` 367 行单体函数重构为 `productApp` 分阶段装配结构（`initCore` / `initIntegrations` / `initEditorAndCompile` / `initAdminAndTemplates` / `initWebPages` / `startBackgroundWorkers` / `buildHandler`），完成全量单元测试、竞态检测及 PostgreSQL 17.2 + Chrome 集成验收 | `go vet` / `go build` / `go test -race` + 15 个 PG17/Chrome 集成包全绿 |
| Cycle 5 | `c190c5c595` | 全量代码与测试深度审查修复（5 批次）：新增 `00049` 迁移（封禁用户鉴权拦截、附件 `byte_size`、集群 `realtime_cluster_events` Outbox 补放）、Yjs CRDT 结构清洗与因果时钟同步、24h 历史记录后端强约束、gVisor 容器同步清理、Git/Dropbox/RemoteSync/References/Workbench 配额与特性门禁闭环、进程后台协程优雅收尾及备份脚本加固 | 本地 43 包 `-race -cover` + PG17.2 + Chrome 全绿；Contabo gVisor `texexec.test` + 10 项在线 E2E 全绿 |
| Cycle 6 | `4c910...` / Cycle 6 | 内存与性能深度优化（7 项）：①`webpages` 按语言懒加载与负缓存；②`00050` 缓存 `content_sha256`、`SnapshotForCompile` 零 S3/零哈希与按需裁剪 TOAST；③`CommitEditorUpdate` 单次 Yjs CRDT 应用；④`If-None-Match` 零字节 `304` 与构建历史有界保留；⑤`watchEditorMaintenance` 零连接挂起；⑥`compilejobs` 进程内事件通知；⑦有界连接池与单进程 `syntrofic-tex all` | 本地 43 包全绿 + Contabo 对比压测 |
| Cycle 7 | 本次优化 | 多用户并发编译双层优化（9 项）：①不可变同快照跨用户预览缓存克隆与 `pg_advisory_xact_lock` 进行中编译合并（保留用户 `buildId` 与 `compile_auxiliaries` 所有权隔离）；②未启动 `queued` 快照原地替换与 River `Priority 1..4` 快慢车道；③`StreamingImageExecutor` 惰性逐图流式写入 tar；④纯 Go 进程内 SyncTeX v1 求值（零容器）；⑤纯 Go Docker Engine Unix Socket HTTP/Upgrade 客户端（消除 CLI fork）；⑥按编译器分级沙箱配额与 `/proc/meminfo` `MemAvailable` 自适应并发门控；⑦磁盘内容寻址跨项目 PNG 缓存；⑧一次性 gVisor 待命热容器池与 `stdin/stdout` tar 直通流；⑨只读挂载预热 `lualatex` 字体缓存（`ctexart` 冷启动由 50.8s 降至 ~2s） | 见本次双机压测结果 |
