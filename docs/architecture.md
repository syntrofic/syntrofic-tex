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
        MainSrv["cmd/syntrofic-tex (HTTP 服务 + River Worker)"]
        Importer["cmd/syntrofic-tex-import (MongoDB/历史迁移 CLI)"]
        Wasm["cmd/editor-wasm (前端 Ygo CRDT 编译目标)"]
    end

    subgraph Domain["业务领域模块"]
        Web["表现层: webpages, preferences, notifications, learn, openin"]
        RT["实时与协作: realtime, collaboration, textops, tracked, anchors, annotations, chat, reviewhistory"]
        Core["核心项目域: projects (7856行), templates, history, accountfeatures"]
        Compile["编译沙箱: compilejobs, texexec, texprofiles"]
        AdminOps["管理与运维: admin, siteops, sourceoffer, connstats"]
        Integ["外部集成与网关: projectmcp, errorassistant, workbench, gitbridge, gitaccess, dropboxsync, remotesync, references"]
    end

    subgraph Infra["持久化与外部依赖"]
        PG["PostgreSQL 17 (48 Migrations + River Queue + LISTEN/NOTIFY)"]
        S3["S3 / s3lite (私有项目原图与模板图片)"]
        OIDC["Casdoor OIDC IdP"]
        Sandbox["gVisor Docker (TeX Live / Pandoc / Python)"]
        ExtAPI["Dropbox / GitHub / GitLab / Gitea / Zotero / Mendeley / AI Gateway / Remote URL"]
    end

    Browser --> Health
    CLI --> Health
    Health --> Maint --> CSRF --> AuthMW --> GuestMW --> MainSrv
    MainSrv --> Web & RT & Core & Compile & AdminOps & Integ
    Importer --> Core & Infra
    RT --> PG
    Core --> PG & S3
    Compile --> PG & Sandbox
    AuthMW --> OIDC
    Integ --> ExtAPI & PG
```

---

## 2. 内部 Go 包全量依赖图（Cycle 3：`43` 包，162 条内部依赖边）

```mermaid
flowchart LR
    subgraph AppRoot["应用组合根"]
        cmd_srv["cmd/syntrofic-tex"]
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
        projects["internal/projects (36 files, 7423 lines)"]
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
    preferences --> auth
    notifications --> auth & httpapp & objectid
    learn --> remotefiles
    openin --> auth & projects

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
    compilejobs --> auth & httpapp & objectid & projects & texprofiles
    texexec --> compilejobs & projects & texprofiles

    %% 集成与网关依赖
    projectmcp --> annotations & chat & collab & anchors & compilejobs & gitaccess & history & projects
    workbench --> auth & httpapp & postgres
    errassist --> auth & projects
    gitaccess --> accfeat & auth & httpapp & objectid & postgres
    gitbridge --> objectid
    dropboxsync --> auth & gitbridge & httpapp & postgres & projects & secretbox
    remotesync --> auth & gitbridge & httpapp & objectid & postgres & secretbox
    references --> auth & compilejobs & httpapp & postgres & projects & remotefiles & secretbox

    %% 管理与基础依赖
    admin --> accfeat & auth & connstats & history & httpapp & objectid & postgres & projects & siteops & templates & workbench
    auth --> connstats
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
    RT1->>PG: SELECT pg_notify('syntrofic_tex_realtime', clusterEnvelope)
    Note right of PG: 载荷 > 7500B 自动降级为 reconnectGracefully 信令
    PG-->>RT2: LISTEN WaitForNotification(payload)
    RT2->>RT2: 检查 env.Origin != instanceID 后本地房间广播
    RT2-->>C2: 5::: otUpdateApplied / wasmUpdateApplied
```

### 3.2 TeX 异步编译与 S3 私有原图解析链路

```mermaid
sequenceDiagram
    autonumber
    participant UI as 浏览器 / MCP
    participant CJ as compilejobs
    participant Prj as projects + ImageStore(S3)
    participant River as River Worker (PostgreSQL)
    participant Exec as texexec (gVisor Sandbox)

    UI->>CJ: POST /project/{id}/compile
    CJ->>Prj: SnapshotForCompile(userID, projectID)
    Prj-->>CJ: 源码 + 图像引用 (ObjectID, Size, SHA-256)
    CJ->>River: 插入 compileJob 事务队列 (状态 queuing)
    River->>Exec: Execute(BuildPlan, AuxiliaryFiles)
    Exec->>Prj: ImageStore.ReadPrivate(objectID)
    Prj-->>Exec: S3 SigV4 GET 原始图片字节 + SHA-256 校验
    Exec->>Exec: 挂载输入与辅助缓存目录运行 gVisor latexmk (-norc -no-shell-escape)
    Exec-->>CJ: 回传 output.pdf / log / .idx / .gls / .bcf 等白名单产物
    CJ->>River: finish 写回 compile_builds & compile_artifacts
    UI->>CJ: GET /project/{id}/output/cached/output.overleaf.json 或 artifact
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

## 5. 基线架构诊断与量化指标

| 指标项 | 基线现状（`c2165cd661`） | 架构问题诊断 |
| --- | --- | --- |
| Go 包总数 / 非测试代码行数 | 39 个内部+入口包 / ~41,501 行 | 存在横向样板重复与大包职责过载 |
| `^[0-9a-f]{24}$` ObjectID 正则重复 | **13 处**（分布于 12 个包） | 需收口为纯零依赖 `internal/objectid` 包 |
| AES-256-GCM 加解密样板代码 | **4 处**（`dropboxsync`、`references`、`remotesync`、`projects`） | 需收口为纯零依赖 `internal/secretbox` 包 |
| HTTP JSON 编解码样板函数 | **10 处** `writeJSON` / `respond` / `readJSON` | 需收口至 `internal/httpapp` 统一提供 |
| OAuth / 站点 Origin 校验重复 | **2+ 处** `publicOrigin` | 需收口至 `httpapp.PublicOrigin` |
| 最大单体包 `internal/projects` | **37 个文件 / 7,856 行**（`projects.go` 743 行） | 图片存储（S3/内存/目录）与项目树/分享/历史/Git 混在同一包内 |
| 表现层依赖耦合 `internal/webpages` | **13 个 `Set*` 注入方法**、直连 7 个业务包 | 初始化顺序脆弱，模板所需数据可直接聚合为单一清晰的 `Config`/`Hooks` 结构 |
| 组合根复杂度 `cmd/syntrofic-tex/product.go` | **367 行单体函数** | 所有路由/中间件/服务装配混杂，拆分领域装配子函数更清晰 |
| 无效的包依赖边 `-> texprofiles` | `admin`、`gitaccess`、`history`、`cmd` 仅读取 `DefaultTimeoutSeconds` 常量 | 属于非必要的编译超时配置耦合，可收敛传递边界 |

---

## 6. 迭代重构路线图与演进记录

- **Cycle 1（本轮）**：抽取并统一基础设施原语 —— 新增 `internal/objectid`、`internal/secretbox` 与 `internal/httpapp` JSON/Origin 工具函数，全面消除 13 处正则、4 处 AES-GCM、10 处 JSON helper 与重复 `publicOrigin`。
- **Cycle 2**：领域存储解耦 —— 将 `projects` 中的 `ImageStore`（S3/内存/目录实现与环境变量装载）独立为 `internal/imagestore`；清理 `admin/features.go` 与 `dropboxsync` 的跨包 SQL / 冗余依赖边。
- **Cycle 3**：拆分 `internal/projects` 巨型文件（`projects.go` 按只读视图/快照/生命周期拆分），收敛 `webpages` 的 13 个 `Set*` 方法为结构化 `Options/Hooks`，并将 `cmd/syntrofic-tex/product.go` 按子系统拆分为清晰的装配函数。
- **Cycle 4**：全面审计循环依赖风险与表访问边界（如 `gitaccess`/`history`/`admin` 与 `accountfeatures`、`texprofiles` 的默认超时收口），验证全部单元测试与端到端行为零回归并定稿 `docs/architecture.md`。

### 演进记录

| 周期 | Commit | 主要变更与指标改善 | 验证状态 |
| --- | --- | --- | --- |
| Baseline | `c2165cd661` | 完成 P0–P3 全量修复并通过本地 PG + Chrome 全量验收（39 包，41,501 非测试行） | `go vet` / `go test -race` 全绿 |
| Cycle 1 | `0c95af810b` | 抽取 `internal/objectid`（收口 13 处 `^[0-9a-f]{24}$` 与多处 12B ID 生成）、`internal/secretbox`（统一 4 处 AES-256-GCM 密盒）、`httpapp.WriteJSON/ReadJSON/PublicOrigin`（收口 10 处 JSON helper 与 Origin 校验）；42 包，41,428 行 | `go vet` / `go build` / `go test -count=1 -race ./...` 全绿 |
| Cycle 2 | `205f0b1aae` | 抽取零内部依赖存储包 `internal/imagestore`（S3 SigV4 / 目录 / 内存实现及环境变量装载，497 行），`internal/projects` 通过兼容别名保持接口无损并拆分 `projects.go`（743→326 行）为 `projects.go` + `tree.go`（289 行）+ `snapshot.go`（143 行）；43 包，7,423 行 | `go vet` / `go build` / `go test -count=1 -race ./...` 全绿 |
| Cycle 3 | `pending` | 收口 `webpages.Service` 的 12 个 `Set*` 为单结构体 `Configure(webpages.Options)` 并以 `webpages.DropboxFlash` 移除 `webpages → dropboxsync` 依赖；在 `accountfeatures` 提供默认编译超时常量，裁剪 `admin` / `gitaccess` / `history` / `messages` 的 4 条冗余 `texprofiles` 边（内部边降至 162） | `go vet` / `go build` / `go test -count=1 -race ./...` 全绿 |
