# Syntrofic TeX 下一代架构重构与极致瘦身计划

> **状态**：待执行设计规范（已基于全仓静态盘点 + Contabo 真机实测拆解定稿）  
> **Git 基线**：`main` @ `62d39d9910`（已完成 Cycle 1–7，100% 兼容上游 Ayakaleaf Pro `pro-v6.3.4`）  
> **基准时间**：2026-12-13  

---

## 1. 基线度量、压测剖析与总体目标

### 1.1 当前代码与数据库规模基线

通过脚本扫描 `backend/cmd` 与 `backend/internal` 以及迁移目录，当前精确规模如下：

- **Go 包数量**：`44` 个 package（含 `cmd/syntrofic-tex`、`cmd/syntrofic-tex-import`、`cmd/editor-wasm`）
- **生产代码行数**：`239` 个非测试 `.go` 文件，共 **`46,174` 行**
- **测试代码行数**：`122` 个 `*_test.go` 文件，共 **`19,442` 行**
- **SQL 迁移文件**：`50` 个脚本（`00001`–`00050`），共 **`1,501` 行**

关键体积热点包（Prod LOC Top 12）：

| 包路径 | 非测试文件数 | Prod LOC | Test LOC | 核心膨胀与优化抓手 |
| --- | :---: | :---: | :---: | --- |
| `internal/projects` | 36 | 7,834 | 1,935 | 碎片文件过多、逐文件 SQL 导入/克隆、4 轨附件存储、分享/邀请/访客样板 |
| `internal/compilejobs` | 17 | 3,749 | 1,107 | `syncWorker` 死队列、同步工具走 River 轮询、大对象读写 PG |
| `internal/legacyimport` | 14 | 3,278 | 945 | 纯离线 MongoDB 导入代码滞留在在线 `internal/` 包树 |
| `internal/texexec` | 13 | 2,551 | 1,427 | 每次构建即抛 `runsc` 容器、无差别拷贝字体缓存、重复包装 `WordCount`/`Sync` |
| `internal/history` | 9 | 2,500 | 545 | 树快照还原与 Diff 逻辑大量复用 `projects` 未统一、受 `project_legacy_members` 耦合 |
| `internal/admin` | 10 | 2,057 | 579 | 大量跨表手写 SQL 与事务/鉴权样板 |
| `internal/remotesync` | 7 | 2,001 | 607 | 与 `dropboxsync`、`references` 重复实现 OAuth2/Token 密盒与三路树合并 |
| `internal/workbench` | 9 | 1,941 | 486 | `errorassistant` (`292` LOC) 仅单一调用可内聚 |
| `internal/realtime` | 10 | 1,865 | 215 | 单机模式无条件写入 `realtime_cluster_events` Outbox 与 PG 握手票据 |
| `internal/dropboxsync` | 5 | 1,484 | 470 | OAuth2 PKCE、Token 刷新与三路树合并重度重复 |
| `internal/annotations` | 5 | 1,351 | 330 | 重复实现 `authorize()` 成员/只读锁与 JSON 编解码 |
| `internal/references` | 7 | 1,279 | 209 | 重复 OAuth 状态机与审计记录逻辑 |

### 1.2 Contabo 真机实测剖析（定位短板与隐藏瓶颈）

在 Contabo（4 vCPU / 8 GB RAM / TeX Live 2026 `texlive-full` 28.8 GB 镜像，Docker + gVisor `runsc --platform=systrap`）完成与 Ayakaleaf Pro `6.3.4` 的 15 场景对比压测（详见 [ayakaleaf_vs_syntrofic_benchmark.md](file:///Users/fengyuchen/.gemini/antigravity/brain/11de4021-f696-4814-a9da-4c5693086664/ayakaleaf_vs_syntrofic_benchmark.md)）及容器内微基准拆解：

1. **已领先优势（重构期间必须 100% 保持）**：
   - 空闲内存 `89.7 MB` vs 上游 `1,451.8 MB`（低 **`16.2x`**）；8 用户重负载峰值 `194.5 MB` vs `2,118.9 MB`（低 **`10.9x`**）；
   - Web/API 与 SSR 延迟 `3.2–12.4 ms` vs `15.9–48.3 ms`（快 **`2.1x–6.7x`**，CPU 核秒低 **`19.1x`**）；
   - 纯 Go `SyncTeX` 求值 `2.8 ms` vs `15.4–16.3 ms`（快 **`5.5x`**）；
   - 16 用户同项目编译风暴 `2,694 ms`（1 次沙盒、`3.03 cpu-sec`）vs 上游 `4,533 ms`（`5.27 cpu-sec`）。
2. **实测暴露的核心短板与 4 大隐藏瓶颈**：
   - **瓶颈 A —— 单项目/独立项目 TeX 编译延迟与沙盒 CPU 损耗**：
     - 压测表现：`S2` 单项目冷启动 `1,910 ms`、增量 `1,283 ms`，`P2` 12 用户独立编译 `5.77s / 17.48 cpu-sec`（上游裸跑 `210–301 ms` / `1.04s / 3.87 cpu-sec`）。
     - **Contabo `runsc` 容器内微基准实测拆解**：
       - 新建容器冷跑 `latexmk`：**`1,516.0 ms`**（丢弃 gVisor Sentry LISAFS/dentry/page cache，外加 `compileStandbyCmd` 在非 `lualatex` 编译时也无差别执行 `cp -a /fontcache/. /work/texmf-var/`）；
       - 同一热 `runsc` 容器内二次 `latexmk`（Sentry VFS 缓存热命中）：**`799.1 ms`**（立省 `717 ms`）；
       - 同一热 `runsc` 容器内跳过 Perl `latexmk`（200+ `.sty` 文件 MD5 遍历）直接单遍 `pdflatex`：**`552.6 ms`**；
       - 叠加 `mylatexformat.ltx` 预编译导言区 `.fmt`：**`416.6 ms`**（其中 `301.5 ms` 为 28.8 GB `texlive-full` 的 `4.3 MB` `ls-R` 在 `systrap` 下的固有启动底噪；对 `ctexart`/`tikz`/`beamer` 等重宏包项目，`fmt` 缓存可额外砍掉 `1.5s–3.5s` 导言区重复加载！）。
   - **瓶颈 B —— `WordCount` 队列与容器重度绕路**：
     - 压测 `S7` 耗时 **`1,045 ms`**（写 River PostgreSQL 表 → 75ms 轮询等待 → 写宿主机 `/tmp` → 冷起 gVisor 容器运行 Perl `texcount`），而上游仅 `76 ms`。
     - 同时 `syncWorker` / `tex_synctex` 队列已成为纯 Go `EvalSyncTeX` 上线后的死代码，`conversion` 与 `templatePreview` 同步 HTTP 接口也在单进程内强行经由 PG 轮询。
   - **瓶颈 C —— 实时打字与历史触发器的 PostgreSQL 写放大**：
     - 每次按键在 [store.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/collaboration/store.go#L136-L229) 中从零反序列化并 `DELETE + INSERT` 全量重写 `document_updates`，同时全量覆写 `project_entries.body`；
     - `UPDATE projects SET revision = revision + 1` 触发 [00050_cache_attachment_sha256_and_history_bytes.sql](file:///Users/fengyuchen/Desktop/tex/backend/internal/postgres/migrations/00050_cache_attachment_sha256_and_history_bytes.sql#L32-L82) 的 `capture_project_history`，**全项目扫描**并在 `history_entries` 插入一份完整 `.tex` 正文拷贝；
     - [product.go](file:///Users/fengyuchen/Desktop/tex/backend/cmd/syntrofic-tex/product.go#L486) 无条件调用 `ConfigureCluster`，单机每次按键也要 `INSERT realtime_cluster_events` + `pg_notify`，每次 WebSocket 握手也读写 `realtime_tickets`。
   - **瓶颈 D —— PostgreSQL 大对象 (`BYTEA`/`JSONB`) 膨胀与 4 轨附件割裂**：
     - `compile_builds.input` 保存整套 `.tex/.bib` 源码全文 JSON；`compile_artifacts` 把几 MB `output.pdf` 存进 PG `BYTEA`，且跨用户缓存命中 `cloneCachedBuildTx` 时**跨行整份复制 PDF `BYTEA`**；`compile_auxiliaries` 用 base64 JSONB 存最大 `32 MB` 辅助文件；
     - 非图片二进制附件（`.pdf`/`.eps`/`.ttf`/`.zip`）仍直接塞进 `project_attachments.content` 与 `history_entries.content` `BYTEA`；每次上传图片保存后立刻执行 `ReadPrivate` 全量回读校验（双倍 I/O）。

### 1.3 重构总体量化目标

| 维度 | 当前基线 (`62d39d9910`) | 重构后目标 | 核心改进幅度 |
| --- | --- | --- | --- |
| 非测试 Go 代码量 (`backend/`) | `46,174` 行（44 包 / 239 文件） | **`~34,000–36,000` 行**（~24 核心包） | **净减 `~10,000–12,000` 行（-22% ~ -26%）** |
| SQL 迁移脚本数 / 行数 | `50` 个文件 / `1,501` 行 | **`1` 个基线 + 演进迁移**（基线 `~550` 行） | **减少 `~950` 行重复 DDL/函数** |
| 单项目增量 gVisor 编译延迟 (`S2`) | `1,283 ms` | **`~350–550 ms`**（选配 `runc` 可达 `<150 ms`） | **延迟降 `57%–72%`，CPU 核秒降 `65%+`** |
| 字数统计 `WordCount` (`S7`) | `1,045 ms`（gVisor + River） | **`< 2 ms`**（纯 Go 进程内求值） | **提速 `500x+`，零容器/零 DB 写入** |
| 实时编辑 PG 写入与历史膨胀 | 全量重写 CRDT + 全项目触发器 + Outbox | 热文档缓存 + 增量追加 + `O(1)` 触发器 + 单机内存广播 | **PG 写入与 WAL/IOPS 下降 `85%–95%`** |
| 大二进制存储与 PDF 下载 | PG `BYTEA`/`JSONB` 四轨割裂 | 全栈 `sha256` 去重 CAS `blobstore` + `sendfile` | **零 PDF 跨行拷贝、上传零双倍回读** |

### 1.4 六阶段执行总览清单

- [x] **Phase 1 — 编译沙盒引擎大改**：项目级粘性热会话沙盒 + 增量 TAR + 单遍/导言区 `.fmt` 快车道 + 零拷贝 `lualatex` 字体缓存（预期：增量 `1,283 ms → ~350–550 ms`）
- [x] **Phase 2 — 纯 Go `TeXcount` 与同步工具去队列化**：删除 `syncWorker` / `wordCountWorker` 死队列与绕路，同进程直调 `conversion`/`templatePreview`（预期：`WordCount` `1,045 ms → < 2 ms`，**净减 `~350` 行**）
- [ ] **Phase 3 — 实时协作热房间、增量 CRDT 与单机零 Outbox**：按需集群开关 + 内存热 `*ygo.Doc` 缓存与增量压缩 + `capture_project_history` 单条目 `O(1)` 触发器（预期：实时写放大降 `85%–95%`）
- [ ] **Phase 4 — 全栈统一 CAS `blobstore` 与编译表去大对象化**：合并 4 轨附件存储至按 `sha256` 去重的 `blobstore`，消除 `compile_artifacts` / `compile_auxiliaries` / `compile_builds.input` PG TOAST 膨胀（预期：**净减 `~700` 行** + 下载 `sendfile` 零拷贝）
- [ ] **Phase 5 — SQL 迁移基线折叠与离线 `legacyimport` 剥离**：50 个迁移合成 `00050_baseline_schema.sql`（自动平滑衔接存量 `v50` 库），`legacyimport` (`3,278` 行) 迁入 `cmd/syntrofic-tex-import`（预期：核心在线包立减 `3,278` 行 + SQL 减 `~950` 行）
- [ ] **Phase 6 — 全仓模块收敛、批量 `TreePatch` 与横切样板消除**：统一路径校验/事务/项目权限守卫、`unnest` 批量 `ApplyTreePatchTx`、`internal/integrations` 三合一 OAuth 与三路树合并、碎片文件与微型包收敛（预期：**净减 `~5,800–7,000` 行**）

---

## 2. 目标架构全景图

### 2.1 重构后模块分层与存储/沙盒拓扑

```mermaid
flowchart LR
    Client["Web / Socket.IO / Git Smart HTTP / MCP 客户端"] --> Router["统一 HTTP / WS 路由与中间件链"]

    subgraph Server["Go 核心服务端 (~24 个高内聚包)"]
        CoreLeaf["零依赖原语叶包: objectid / secretbox / pathutil / httpapp"]
        Account["账户与权限: auth / accountfeatures / preferences / notifications"]
        Projects["项目管理与树引擎: projects (Guard + Batch TreePatch) / history / templates"]
        Collab["实时与协作: realtime (单机零Outbox) / collaboration (热Doc缓存) / annotations / chat"]
        Compile["编译调度与轻量工具: compilejobs (Coalescer + 纯Go SyncTeX & TeXcount) / texprofiles"]
        Integ["外部集成: integrations (Shared OAuthLink + 3-Way TreeSync) / gitbridge / projectmcp / workbench"]
        Ops["站点管理: admin / siteops / webpages / connstats"]
    end

    Router --> Account & Projects & Collab & Compile & Integ & Ops
    Projects & Collab & Compile & Integ --> CoreLeaf

    Compile -->|"1. 粘性热会话 (按 project_id 严格隔离)"| SandboxPool["Sticky gVisor Session Pool (Exec 复用 + 增量 TAR + 单遍/.fmt + RO 字体缓存)"]
    Projects & Collab & Compile -->|"2. 仅元数据 / 增量 WAL / 队列"| PG[("PostgreSQL 17 (单一基线 Schema + O(1) History 触发器)")]
    Projects & Compile -->|"3. SHA-256 全局去重 + 内核 sendfile"| CAS[("Unified CAS BlobStore (本地目录 / S3)")]
```

### 2.2 项目级粘性热会话沙盒增量编译时序图

```mermaid
sequenceDiagram
    autonumber
    participant Client as 浏览器 / MCP
    participant CJ as compilejobs
    participant Pool as Sticky Session Pool
    participant Exec as gVisor Session Container (project_id 专属)
    participant CAS as Unified CAS BlobStore

    Client->>CJ: POST /project/{id}/compile
    CJ->>CJ: 查询同项目可复用成功构建 / advisory lock 合并进行中构建
    CJ->>Pool: acquireProjectSession(projectID, spec, userID, auxKey)
    alt 首次冷启动（无绑定会话）
        Pool-->>Exec: 认领预热空白容器（或创建）并绑定唯一 project_id
        CJ->>CAS: 仅按需读取变更/新增图片（跳过未改动文件）
    else 命中热会话（Sentry VFS 缓存已热）
        Pool-->>Exec: 复用同项目容器（对比 syncedFiles 仅传改动 .tex 增量 TAR）
        Note right of Exec: 若 auxOwnerKey 切换或 ColdCompile，先清空 /work/result 并灌入该用户 aux
    end
    CJ->>Exec: docker exec -i (Delta TAR + .compile.sh 控制头) -> stdin
    Exec->>Exec: 单遍 pdflatex(+preamble.fmt) 快车道；若引用未收敛自动补跑 latexmk
    Exec-->>CJ: stdout tar 流直传 status / output.pdf / output.synctex.gz / aux 包
    CJ->>CAS: SaveCAS(sha256) 写入构建产物与压缩 aux 归档（去重免重复写）
    CJ-->>Client: 返回 buildId & 产物元信息；下载走 CAS sendfile / ETag 304
```

---

## 3. 六大实施阶段详细技术方案

### Phase 1：编译沙盒引擎大改 —— 项目级粘性热会话沙盒 + 增量 TAR + 单遍/`.fmt` 快车道

**现状代码**：[executor.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/executor.go)、[sandbox_pool.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/sandbox_pool.go)、[docker_api.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/docker_api.go)、[compile.sh](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/compile.sh)、[fontcache.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/fontcache.go)、[resources.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/resources.go)。

#### 改造任务清单

- [x] **1.1 `docker_api.go` 增加流式 `execContainer` 通道**
  - 新增 `createExec`（`POST /containers/{id}/exec`，`AttachStdin`/`AttachStdout`/`AttachStderr` 按需开启）、`startExecUpgrade`（`POST /exec/{execID}/start`，复用 HTTP `Upgrade: tcp` + `demuxDockerStream` 读写原始流）以及 `inspectExecExitCode`（`GET /exec/{execID}/json`）。
  - **关键细节**：每次 `execContainer` 复用同一个独立 EOF 生命周期，容器内命令无需自研二进制分帧解析器，`tar -xf - -C /work` 收到 stdin EOF 即执行，打包 `tar -cf -` 写完即退出并闭合 stdout EOF，失败时可通过 `cancel` 触发同步 `removeContainer(force=1)` 连带清光容器内全部孤儿进程。

- [x] **1.2 `sandbox_pool.go` → `session_pool.go`：按 `project_id` 严格隔离的粘性会话池**
  - **安全隔离铁律**：
    1. 每个热会话容器在创建或认领时永久绑定唯一 `(project_id, spec)`，**生命周期内绝不服务第二个项目**；
    2. 保持 `NetworkMode: "none"`、`IpcMode: "none"`、`ReadonlyRootfs: true`、`CapDrop: ["ALL"]`、`SecurityOpt: ["no-new-privileges"]`、`NanoCpus`、`Memory`、`MemorySwap`、`PidsLimit`。
  - **容器生命周期与回收**：
    - 主进程启动命令改为：`mkdir -p /work/project /work/result /work/texmf-var /work/texmf-config /work/cache && exec sleep 86400`；后台维持 1 个未绑定项目的空白待命容器（与现有 `desiredWarmPoolSize()` 机制融合）。
    - 每个 `projectSession` 维护：`mu sync.Mutex`（同项目同一时间直接锁复用；若罕见地被同项目另一个不同参数并发占用，不阻塞而是直接启用一次性容器）、`syncedFiles map[string]fileMeta`（路径 → `{sha256/crc32, size, mtime}`）、`auxOwnerKey string`（`userID + "\x00" + auxKey`）、`preambleHash string`、`lastUsed time.Time`。
    - 会话容量：`SYNTROFIC_TEX_SESSION_POOL_SIZE`（默认按内存自适应 `2..8`）、空闲 TTL `90s`（`SYNTROFIC_TEX_SESSION_IDLE_SECONDS`）、单容器最大寿命 `15m`。
    - 与 [resources.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/resources.go#L99-L171) `memoryGate` 联动：**在 `acquire` 发现 `MemAvailable` 不足或超过池上限时，按 LRU 优先同步销毁其他项目的空闲热会话释放内存，再进入等待门控**。
    - 一旦任一构建出现 `DeadlineExceeded`、`Canceled` 或流协议异常，强制退出时不放回池内，直接同步 `removeContainer(force=1)` 销毁。

- [x] **1.3 `executor.go` 实现增量 Delta TAR 同步与 `auxOwnerKey` 隔离**
  - 在持有会话锁后比对 `snapshot.Files` 与 `session.syncedFiles`：
    - 只有**新增或 SHA-256/CRC32 变化**的文件才读取字节并写入本次 TAR，**未变更的附图连 `input.ResolveImage` 都不调用（零 S3 / 零磁盘读）**；
    - 被删除的路径列表通过 TAR 内的 `/work/.deleted_files` 下发，容器在解包后立即批量 `rm -f` 并清理空目录。
  - **跨用户辅助文件隔离不变量防护**：
    - 检查当前 `session.auxOwnerKey == input.UserID + "\x00" + input.AuxKey` 且 `!input.ColdCompile`：
      - 若一致且容器内已具备该轮构建结果，直接复用 `/work/result` 中的热 `.aux`/`.bbl`/`.fdb_latexmk`（零重新传输，仅清空临时标记）；
      - 若切换了协作用户（或 `ColdCompile` / 首次绑定位）则下发 `/work/.reset_result` 标记，清空容器内 `/work/result/*` 后灌入当前用户自己的 `input.AuxiliaryFiles`，确保 `TestCompileAuxiliariesAcrossRevisions` 等多用户所有权隔离测试 100% 成立。
  - **Draft 模式源文件污损防护**：
    - 修复当前 [compile.sh](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/compile.sh#L29-L32) 直接覆写 `./$root_file` 的设计：在热会话中进入 `draft=true` 时，先将 `./$root_file` 备份至 `/work/.orig-root` 并通过 `trap 'mv -f /work/.orig-root "./$root_file" 2>/dev/null || true' EXIT` 无条件还原，防止下次切回正常编译时把 `\PassOptionsToPackage{draft}{...}` 残留进正文。

- [x] **1.4 `compile.sh` 单遍引擎快车道 + `pdflatex` 导言区 `.fmt` 预编译缓存**
  - **单遍直出快车道**：当 `/work/result/output.aux`（或等价 `.fdb_latexmk`）已存在且非 `ColdCompile`、`!usesBibChange` 时：
    1. 记录 `/work/result` 下参考控制文件（`output.aux`、`output.toc`、`output.bcf`、`output.out`、`output.idx`、`output.glo`）的合并校验和；
    2. 直接调用 1 遍底层命令（`pdflatex` / `xelatex` / `lualatex` 加上 `-no-shell-escape -interaction=nonstopmode -synctex=1 -recorder -output-directory=/work/result -jobname=output`）；
    3. 当且仅当：退出码为 0、`/work/result/output.pdf` 非空、`output.log` 不含 `Rerun to ` / `There were undefined references` / `Label(s) may have changed` / `Please (re)run Biber|BibTeX`、且上述控制文件校验和与运行前完全一致时，**跳过 Perl `latexmk` 直接打包输出**（实测省 `~250ms` Perl 扫描开销）；任何一项不满足则立即无缝继续运行 `latexmk -norc -no-shell-escape ...` 收敛所有交叉引用与参考文献。
  - **导言区 `.fmt` 缓存（针对 `pdflatex` 且无 `draft` 插入）**：
    - 计算主文件 `\begin{document}` 之前片段的哈希并由容器比对 `/work/result/.preamble.hash`；若缺失则利用 TeX Live 自带 `mylatexformat.ltx` 生成 `/work/result/preamble.fmt`（失败静默跳过，零影响）；若命中且文件仅改正文部分，单遍快车道附加 `-fmt=/work/result/preamble` 运行（失败时自动清除 `.fmt` 并回退标准 `pdflatex`）。

- [x] **1.5 零拷贝只读 `lualatex` 字体缓存与可选非沙盒模式**
  - 彻底移除 `compileStandbyCmd` 中的 `cp -a /fontcache/. /work/texmf-var/`。
  - 仅在 `snapshot.Compiler == "lualatex"` 时挂载 `fontDir + ":/fontcache:ro"`，容器环境变量注入 `TEXMFCACHE=/fontcache:/work/texmf-var` 与 `TEXMFSYSVAR=/fontcache`，让 `luaotfload` 原生只读命中缓存；`pdflatex`/`xelatex` 零挂载、零拷贝。
  - 在 `resources.go` 中支持 `SYNTROFIC_TEX_SANDBOX_RUNTIME=runsc|runc`（默认强校验必须为 `runsc`；仅当同时显式设置 `SYNTROFIC_TEX_SANDBOX_RUNTIME=runc` 与 `SYNTROFIC_TEX_ALLOW_UNSANDBOXED_RUNC=true` 时允许降级至标准 `runc` 以兼顾无 KVM/嵌套权限的个人极低配设备）。在 [deploy.md](file:///Users/fengyuchen/Desktop/tex/docs/deploy.md) 补充 `runsc` `--file-access=exclusive` 优化指引。

---

### Phase 2：纯 Go `TeXcount` 与同步工具去 River 队列化

**现状代码**：[wordcount.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/wordcount.go)、[sync.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/sync.go)、[tools.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/tools.go)、[compilejobs.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/compilejobs.go)、[conversion.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/conversion.go)、[template.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/template.go)、[mcp.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/mcp.go)、以及 `texexec/{wordcount,sync}.go`。

#### 改造任务清单

- [x] **2.1 新增纯 Go 进程内词数统计引擎 (`internal/compilejobs/wordcount_eval.go`, ~250 LOC)**
  - 完全对齐上游前端与 MCP 消费的 JSON 字段：`encode: "utf8"`、`textWords`、`headWords`、`outside`、`headers`、`elements`、`mathInline`、`mathDisplay`、`errors`、`messages`。
  - **语法与解析覆盖清单**：
    1. 读取 `SnapshotForWordCount` 的内存 `.tex` 文本（零附件、零容器、零临时目录）；
    2. 递归解析 `\input{...}`、`\include{...}`、`\subfile{...}`（相对路径标准化、自动 `.tex` 后缀补全、路径穿越阻断、循环引用栈防护（上限 32 层）、缺文件记录 `errors++` 并写入 `!!! File not found` 到 `messages`）；
    3. 准确处理注释 `%`（跳过转义 `\%`）、原样环境（`verbatim`、`lstlisting`、`minted`、`\verb|...|`）不误计；
    4. 识别标题命令（`\part`、`\chapter`、`\section`、`\subsection`、`\subsubsection`、`\paragraph`、`\subparagraph`、`\title` 含星号 `*` 与可选短标题参数）计入 `headers` 与 `headWords`；
    5. 识别图表浮动体与 `\caption`（`figure`/`table`）及 `\footnote` 计入 `elements` 与 `outside`；
    6. 识别行内公式（`$...$`、`\(...\)`）与行间公式（`$$...$$`、`\[...\]`、`equation`/`align`/`gather`/`multline`/`eqnarray` 等）计入 `mathInline` 与 `mathDisplay`；
    7. 按标准 LaTeX 词边界统计英文/数字词组与 CJK 单字（保持中文文本统计准确）。
  - `wordCountHTTP` 与 `ProjectWordCount` 直接同步调用 `EvalWordCount` 返回，无需任何 DB 写入。

- [x] **2.2 彻底清理死队列并为单进程模式开启直调快车道**
  - 删除已经由纯 Go `EvalSyncTeX` 取代却仍残留在代码里的 `syncWorker` / `syncArgs` / `syncQueue` / `syncExecutor`（[sync.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/sync.go#L52-L125)）与 [sync.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/sync.go)。
  - 删除 `wordCountWorker` / `wordCountArgs` / `wordCountQueue` / `wordCountExecutor` 与 [wordcount.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/texexec/wordcount.go)（保留或改写 `parseWordCount` 测试覆盖到 `wordcount_eval_test.go`）。
  - 为 `compilejobs.Service` 增加进程内局部执行器绑定（`BindLocalExecutor`）：在 `syntrofic-tex all` 与 `SYNTROFIC_TEX_EMBED_WORKER=true` 模式下，同步 HTTP 请求 `RenderTemplatePreviews` 与 `ConvertDocument` 直接使用有界并发信号量在进程内调用 `Executor`，不再把几十 MB 二进制塞进 PG 表后等待 River 轮询（仅保留分离式 `serve + worker` 架构的 River 回退分支）。
  - **预期效果**：`WordCount` 延迟 `1,045 ms → < 2 ms`；River 队列数从 6 个减为 4 个（纯同进程部署实质仅异步长任务依赖队列）；净删 **`~350` 行**胶水代码。

---

### Phase 3：实时协作热房间、增量 CRDT 追加与单机零 Outbox

**现状代码**：[cluster.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/realtime/cluster.go)、[service.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/realtime/service.go)、[product.go](file:///Users/fengyuchen/Desktop/tex/backend/cmd/syntrofic-tex/product.go)、[store.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/collaboration/store.go)、[00050_cache_attachment_sha256_and_history_bytes.sql](file:///Users/fengyuchen/Desktop/tex/backend/internal/postgres/migrations/00050_cache_attachment_sha256_and_history_bytes.sql)。

#### 改造任务清单

- [x] **3.1 单机默认纯内存广播与内存握手票据 (`realtime`)**
  - 在 [product.go](file:///Users/fengyuchen/Desktop/tex/backend/cmd/syntrofic-tex/product.go#L486) 中引入显式环境开关：`if os.Getenv("SYNTROFIC_TEX_CLUSTER") == "true"` 才调用 `a.liveEditor.ConfigureCluster(a.db, databaseURL)`（默认单实例部署关闭跨机 Outbox）。
  - 完善 [service.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/realtime/service.go#L138-L156) 中的 `storeTicket` / `takeTicket` / `ticketProject`：
    - 当 `!s.clusterEnabled()` 时，直接操作 `Service.tickets` 内存 map（带 `handshakeLifetime = 30s` 惰性清理 + `maxHandshakes = 4096` 上限，零 DB 写入），`publishCluster` 即刻零分配返回；
    - 保留多实例 Outbox 逻辑供显式集群模式及 `cluster_test.go` 验证，保证双机/K8s 部署无缝切换。

- [x] **3.2 `collaboration.Store` 活跃文档有界缓存 + 增量 `document_updates` 追加压缩**
  - **严格保留语义契约**：不延迟 `projects.revision` 递增——每次真正改动文本的提交仍然同步使 `projects.revision + 1`（确保 `collaboration/integration_test.go`、`history/integration_test.go`、`gitbridge` 与 `remotesync` 测试行为零漂移）。
  - 在 `collaboration.Store` 内添加有界文档缓存（上限 `256` 份活跃文档，LRU 淘汰 + 闲置 `60s` 过期）：
    - 缓存条目结构：`{mu sync.Mutex, docVersion int64, lastSeq int64, rowCount int, deltaBytes int, stateBytes []byte}`；
    - **锁序与一致性保障**：事务先按原有严格锁序获取 `projects FOR UPDATE` → `project_entries FOR UPDATE`，读取 `SELECT e.version, (SELECT coalesce(max(sequence),0), count(*) FROM syntrofic_tex.document_updates ...)`：
      - 若缓存的 `(docVersion, lastSeq)` 与数据库完全吻合，直接复用内存已有 `stateBytes` 重建 `*ygo.Doc`（或直接校验增量），**避免全表 `SELECT payload` 与多条 merge**；
      - 若被 Git push / Restore / 外部进程修改导致版本号或 sequence 失配，自动丢弃缓存并回源 PostgreSQL 加载；
      - 若 `ApplyUpdate` 校验失败、`Commit()` 失败或发生回滚，**立即删除该缓存条目**，杜绝脏内存态污染。
    - **写入端从全量重写改为增量追加**：
      - 当存在变更且累计 `rowCount < 32 && deltaBytes < 65536` 时，直接向 `syntrofic_tex.document_updates` **`INSERT` 本次小增量 `update`（通常 20–200 字节）**，不再每次打字执行 `DELETE FROM document_updates` + 插入几十 KB `merged` 状态；
      - 达到阈值（`32` 条或 `64 KB`）或调用 `Flush`/`ClearDocument`/`Replace*` 时自动合并成 1 条紧凑快照，**PostgreSQL `document_updates` WAL 写入量预计降低 `90%+`**。

- [x] **3.3 `capture_project_history` 单条目 `O(1)` 触发器快车道**
  - 在 `collaboration.writeMaterialized` 以及 `projects` 单文件/单目录重命名、内容修改等明确只改单个 `entry_id` 的事务内执行：`SELECT set_config('syntrofic_tex.changed_entry_id', $1, true)`（事务作用域 `is_local = true`）。
  - 升级 PostgreSQL 函数 `syntrofic_tex.capture_project_history(target_project)`：
    - 当检测到 `NULLIF(current_setting('syntrofic_tex.changed_entry_id', true), '')` 非空时：
      - 直接按主键索引 `(project_id, entry_id)` 仅对这一条 `entry` 关闭旧活跃区间（`SET until_version = current_project.revision`）并插入该单条目的新历史行；
      - 彻底跳过对项目内其余成百上千个未变文件/图片的 `LEFT JOIN project_attachments + NOT EXISTS` 全表比对（时间复杂度从 **`O(N_files)` 降为 `O(1)`**！）；
    - 当 `changed_entry_id` 为空（如整树还原、ZIP 导入、Git 推送、目录递归删除）时自动退回完整集合 diff 路径，100% 保证历史严谨性。

---

### Phase 4：全栈统一内容寻址对象存储 (`internal/blobstore`) 与编译表去大对象化

**现状代码**：`internal/imagestore/*`、[attachments.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/projects/attachments.go)、[legacy_attachment.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/projects/legacy_attachment.go)、[trash_expiry.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/projects/trash_expiry.go)、[store.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/store.go)、[artifacts.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/artifacts.go)。

#### 改造任务清单

- [x] **4.1 升级 `imagestore` → 统一内容寻址 `internal/blobstore`**
  - **Key 设计与老数据零迁移兼容**：
    - 统一使用 `64` 位小写 hex `sha256` 作为新对象的 CAS Key：
      - 本地目录后端：`<dir>/cas/<sha256[0:2]>/<sha256[2:4]>/<sha256>`（两级哈希目录避免单目录文件数爆炸）；
      - S3 后端：`<prefix>cas/<sha256>`；
    - 读取/删除时自动识别 key 格式：若命中旧式 UUID v4（`36` 字符），透明兼容读写原有路径 `<dir>/<uuid>` / `<prefix><uuid>`，**生产存量 S3 对象 100% 免迁移立即可读**。
  - **消除冗余双倍 I/O**：
    - 删除 `projects/attachments.go:67-70` 与 `legacy_attachment.go:38-41` 中的 `ReadPrivate` 回读校验：本地写入采用 `CreateTemp + Write + Sync + Chmod(0600) + Rename` 原子落盘，S3 PUT 请求已强制附带 `x-amz-content-sha256` 由服务端校验完整性；
    - `PutCAS(ctx, data)` 先计算 `sha256` 并检查本地 `os.Stat` 或 S3 `HEAD`（可选内存近期已写 `sha256` 布隆/LRU 缓存），存在则秒级去重短路，不重复写盘/上传。
  - **支持内核级 `sendfile` 零拷贝下载**：
    - `blobstore.Store` 暴露 `OpenReadSeeker(ctx, key) (io.ReadSeekCloser, int64, bool, error)`；本地目录后端直接返回 `*os.File` 给 `http.ServeContent`，Go runtime 在 Linux 上自动走 `sendfile(2)`，大 PDF 下载不再先把整块 `[]byte` 分配进堆内存。

- [x] **4.2 统一项目与历史非文本附件存储 + 无竞态 `blobs` 回收**
  - 在配置了 `blobstore` 时（无论本地目录还是 S3），**所有 `kind == "file"` 的项目上传与转换附件**（不再区分图片还是 `.pdf`/`.eps`/`.ttf`/`.zip`）统一落入 `blobstore` 按 `sha256` 存储；`project_attachments.content` 与 `history_entries.content` 不再写入大块 `BYTEA`。
  - 新增 `syntrofic_tex.blobs (sha256 text PRIMARY KEY, byte_size bigint NOT NULL, touched_at timestamptz NOT NULL)` 与统一 GC 队列：
    - 写入引用前先 `INSERT INTO syntrofic_tex.blobs ... ON CONFLICT (sha256) DO UPDATE SET touched_at = CURRENT_TIMESTAMP`；
    - 后台清理仅扫描 `touched_at < CURRENT_TIMESTAMP - interval '15 minutes'` 且全库 6 处引用表（`project_attachments`、`history_entries`、`template_image_refs`、`templates`、`compile_artifacts`、`compile_auxiliaries`）均无匹配的孤立 `sha256` 执行物理删除，彻底免疫并发上传误删与老旧图片引用泄漏。

- [x] **4.3 编译表彻底去大对象化 (`compile_builds`、`compile_artifacts`、`compile_auxiliaries`)**
  - **`compile_builds`**：
    - 增加 `doc_paths text[]` 字段；编译成功或终态 `finish()` 后直接清空或仅保留编译参数与 `doc_paths` 元数据（单行 `< 1 KB`）；
    - [sync.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/sync.go#L127-L169) 直接通过 `doc_paths` 校验允许暴露的源文件，无需每查一次 SyncTeX 就从 PG 吐出整份带全项目源码的 `input JSONB`；
    - [template.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/compilejobs/template.go#L20-L39) `TemplateBuild` 若 `input` 为元数据态则按 `(project_id, revision)` 从不可变 `history_revisions/history_entries` 重建 `projects.Snapshot` 并解析 CAS 附件，语义 100% 等价。
  - **`compile_artifacts`**：
    - 新增 `byte_size bigint` 与可空 `content bytea`（新构建有 `blobstore` 时 `content = NULL`，产物全部写 `blobstore` 仅在表里保留 `sha256` 与 `byte_size`；未显式配置 S3/DIR 的服务运行期自动在 `os.TempDir()/syntrofic-tex-blobs` 或数据目录下挂载本地 CAS，保证单二进制开箱即用）；
    - `cloneCachedBuildTx` 跨用户复用构建缓存变为**纯 `sha256` 元数据行克隆（0 字节 PDF 复制）**，并发编译风暴时 PG I/O 与磁盘占用趋近于 0。
  - **`compile_auxiliaries`**：
    - 新增 `blob_sha256 text`、`byte_size bigint`；辅助缓存打包为单个紧凑 `gzip/tar` 归档存入 `blobstore`，`files JSONB` 置空，彻底消除每次增量编译对 PG TOAST 的 base64 写放大（-33% 膨胀 + 0 TOAST churn）。

---

### Phase 5：50 个 SQL 迁移折叠为单一基线 + 离线 `legacyimport` 剥离

**现状代码**：`backend/internal/postgres/migrations/00001..00050.sql`、[postgres.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/postgres/postgres.go)、`backend/internal/legacyimport/*`（14 文件，`3,278` 行）。

#### 改造任务清单

- [ ] **5.1 将 50 个 SQL 迁移折叠为唯一基线 `00050_baseline_schema.sql`**
  - 将 `00001..00050` 中历次 `ALTER TABLE`、多次重定义的 `project_membership_active`、`capture_project_history`、`review_ranges` 以及历史数据回填一次性整合成分节清晰、注释完备的单一基线文件 `00050_baseline_schema.sql`（约 `~550` 行，比原 `1,501` 行净减 `~950` 行）。
  - Phase 3 / Phase 4 所需的增量 DDL 紧随其后命名为 `00051_blobstore_and_slim_compile.sql`（若合并实施，亦可全部并入最终基线或保留清晰增量）。
  - **存量 `v50` 数据库零风险无缝兼容机制**（写死在 [postgres.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/postgres/postgres.go#L70-L104) `Migrate` 入口并在单元测试专项验证）：
    - 在启动 `goose` 前用事务+顾问锁检查 `public.goose_db_version`：
      - 若库为全新空库：`goose` 直接运行 `00050_baseline_schema.sql` 及后续 `00051+`，一步建表完成；
      - 若库已从旧版跑到了 `version_id >= 50`（`EXISTS (SELECT 1 FROM public.goose_db_version WHERE version_id = 50 AND is_applied)`）：自动删去 `version_id < 50` 的历史日志行、保留 `version_id = 50` 已应用标记，使老库**零重跑 `00050`、直接从 `00051+` 平滑升级**；
      - 若库处于 `< 50` 的中间版本：清晰报错提示先用旧版升级到 `v50`（或由单测覆盖空库 + `v50` 老库两种路径）。

- [ ] **5.2 剥离 `legacyimport` (`3,278` 行) 出核心服务端模块树**
  - 将 `backend/internal/legacyimport` 整体移入 Go `internal/` 工具链原生支持的工具私有路径：`backend/cmd/syntrofic-tex-import/internal/legacyimport`；同步调整 `cmd/syntrofic-tex-import` 导入路径。
  - **收益**：
    - `cmd/syntrofic-tex` 主服务进程与所有在线领域包的架构视图彻底清净，`backend/internal` 代码量立减 **`3,278` 行**；
    - 离线导入在 `PrepareLegacyAttachment` 阶段直接写入 `blobstore`，进一步降低导入对 PG 的临时压力。

---

### Phase 6：全仓模块收敛、批量 `TreePatch` 与横切样板消除

**现状代码**：`internal/projects` (`7,834` 行)、`internal/remotesync` (`2,001` 行)、`internal/dropboxsync` (`1,484` 行)、`internal/references` (`1,279` 行)、`internal/history` (`2,500` 行)、`internal/annotations` (`1,351` 行) 及跨包散落的 40 处鉴权 / 70 处事务 / 6 套路径校验。

#### 改造任务清单

- [ ] **6.1 统一基础校验、事务模板与 `AuthorizeProjectTx` 守卫**
  - **唯一相对路径真源 (`internal/pathutil` 或 `objectid` 同级零依赖叶包)**：合并 `compilejobs.validRelativePath`、`dropboxsync.safePath`、`texexec.validPath`、`history.validPath`、`projects.validEntryName/archivePath` 等 6 套重复逻辑。
  - **统一事务模板 (`WithTx[T]` / `WithReadTx[T]`)**：用 Go 泛型替代全仓 `70` 处手写 `BeginTx + defer tx.Rollback() + if err != nil { return } + tx.Commit()` 样板。
  - **统一项目鉴权守卫 (`projects.AuthorizeProjectTx` / `ModifyProject`)**：收口分布于 `compilejobs`、`collaboration`、`annotations`、`history`、`chat`、`notifications`、`dropboxsync` 等 10+ 包的 `40` 处手写 `project_membership_active` / `project_legacy_members` / `FOR SHARE` 查询，保证角色校验与封禁拦截全局一致。

- [ ] **6.2 统一树快照模型与声明式批量引擎 `ApplyTreePatchTx` (`projects/patch.go`)**
  - 为 `ImportZIP`、[clone.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/projects/clone.go)、`Template Instantiate`、[git_apply.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/projects/git_apply.go)、`SyncTree`（RemoteGit/Dropbox）和 [restore.go](file:///Users/fengyuchen/Desktop/tex/backend/internal/history/restore.go) 抽取唯一的批量树操作原语 `ApplyTreePatchTx`：
    - 先在内存完成完整树合法性、容量上限、路径冲突和差异规划；
    - 在单一事务内利用 PostgreSQL **`unnest($1::text[], ...)`** 批量执行 `DELETE`、`INSERT project_entries`、`INSERT project_attachments`、`UPDATE`，替代当前逐文件循环单条 SQL（含百个文件的大项目 ZIP 导入或克隆从数百次网络 RTT 缩减至 **3–4 条批量 SQL**！）；
    - 自动收集并统一发布规范化的 `reciveNewFolder`/`reciveNewDoc`/`reciveNewFile`/`removeEntity` Socket.IO 事件。
  - 整理 `internal/projects` 内部的 `36` 个碎片文件，按职责合并高内聚文件（核心模型与鉴权、批量树操作与快照、分享/邀请/访客门禁子层、Git & 远端同步契约），文件数压减至 **`~14` 个**。

- [ ] **6.3 合并外部同步与 OAuth 基础设施 (`internal/integrations`)**
  - 提取 `remotesync` (`2,001` LOC)、`dropboxsync` (`1,484` LOC) 与 `references` (`1,279` LOC) 之间的高度重合层至 `backend/internal/integrations`：
    - `oauthlink`：统一 OAuth `pending` 状态表操作、`secretbox` Token 加密存取、并发刷新锁（`lockAccount`）、解绑审计与重定向错误页映射；
    - `treesync`：统一 GitHub / GitLab / Gitea 与 Dropbox 共用的标准化相对路径映射、基线哈希对比、三路差异规划与冲突保留逻辑，各接入方仅保留几十到两百行纯 HTTP/Git 协议适配器。
  - 预计该领域净减 **`~1,800+` 行**。

- [ ] **6.4 微型包按 DAG 边界内聚并同步更新 `docs/architecture.md`**
  - 在严守严格有向无环图（零循环依赖）的前提下收敛过度拆碎的微包：
    - `internal/errorassistant` (`292` LOC) 并入 `internal/workbench`；
    - `internal/reviewhistory` (`231` LOC) 并入 `internal/collaboration/reviewhistory`；
    - `internal/openin`、`internal/learn` 保持或合并为 `internal/webpages` 的集成子模块，同步化简 `cmd/syntrofic-tex/product.go` 中跨包装配函数指针胶水。
  - 每阶段完成后运行静态依赖图与行数统计，同步更新 [architecture.md](file:///Users/fengyuchen/Desktop/tex/docs/architecture.md)。

---

## 4. 全局安全红线、回归门禁与验收标准

### 4.1 不可违背的工程红线

1. **上游协议与功能 100% 兼容**：所有面向前端与集成端的 HTTP 路由、状态码、JSON 结构、Socket.IO v1 握手与消息帧、`editor.wasm` CRDT 协议、33 个 `projectmcp` 工具以及 Git Smart HTTP 行为保持严格一致。
2. **安全与多租户隔离不降级**：
   - 沙盒默认强制 `runsc`、`--network=none`、`ReadonlyRootfs: true`、`CapDrop: ALL` 与 `Memory`/`CPU`/`PID` 配额；
   - **严禁跨 `project_id` 复用会话容器**；**严禁跨 `(project_id, user_id)` 继承私有 `compile_auxiliaries`**；
   - 保留 `collaboration` 的 Yjs 纯文本 CRDT 清洗校验（禁止非 `latex` 根节点、富文本格式及 Embed 注入）；
   - 保留 `auth` 封禁用户拦截、`secretbox` 密盒加密及产物权限校验。
3. **运维与仓库边界**：
   - 不修改根目录 `PLAN.md`；
   - **绝不执行 `git push` 或发布 Release**；
   - **绝不触碰生产环境 RackNerd (`tex.syntrofic.com`)**；远端验证与压测仅在 **Contabo**（`ssh contabo-fr`，`/opt/texbench`）进行，停服仅使用 `pkill -TERM -x syntrofic-tex`。

### 4.2 每阶段必过验证门禁

1. **本地全量静检与编译检查**：
   ```bash
   cd /Users/fengyuchen/Desktop/tex/backend
   go vet ./...
   GOOS=js GOARCH=wasm go vet ./cmd/editor-wasm
   GOOS=linux GOARCH=amd64 go build ./cmd/syntrofic-tex ./cmd/syntrofic-tex-import
   ```
2. **本地嵌入式 PostgreSQL 17.2 全量竞态与覆盖率测试**：
   - 必须保证全部 Go 包在 `go test -race -cover -count=1 ./...` 下 **100% 通过**（含 Phase 5 的空库建表 & `v50` 存量库无损升级双路径专项测试）。
3. **Contabo 真机 Docker + gVisor 实测与双向回归压测**（Phase 1、2、3、4 完成后执行）：
   - 运行编译出来的 `texexec.test -test.v` 直连 Contabo Docker Engine + `runsc`；
   - 复跑 15 场景对比压测脚本（与本地保留的 `overleaf-pro:6.3.4` 同屏对比 `S1`–`S8`、`S5b`、`P1`–`P5` 延迟、吞吐、CPU 核秒及 cgroup v2 内存峰值），确认目标性能全面达标且清理全部临时压测数据。
