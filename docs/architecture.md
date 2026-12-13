# Syntrofic TeX Architecture

> Last synced: V2 Consolidation & Governance — Phase 1–6 (Cycle 9). All metrics below are measured directly from `go list -json ./...`, Go source line counts, 73-table static SQL ownership scan (`0` cross-package violations), and `internal/postgres/migrations`.

## 1. System Overview

Syntrofic TeX consolidates Ayakaleaf Pro (`pro-v6.3.4`) into a strict 4-layer single Go monolith backed by PostgreSQL 17 (73 tables with unique single-package ownership), a local sharded content-addressable `blobstore`, an in-browser Go WASM Yjs client (`cmd/editor-wasm` + WASM-pure `internal/crdt`), and rootless Docker + gVisor (`runsc`) TeX sandboxes (`internal/texexec`).

```mermaid
flowchart LR
    Browser["Browser SPA + Yjs WASM<br/>(cmd/editor-wasm -> internal/crdt)"]
    MCP["MCP Clients<br/>(projectmcp: Bearer PAT)"]
    CLI["Offline Importer<br/>(cmd/syntrofic-tex-import)"]

    subgraph Monolith["cmd/syntrofic-tex (3 Files, Pure Wiring)"]
        HTTP["HTTP & Web Gateway<br/>(httpapp / siteops / webpages 0-DB / admin 0-SQL)"]
        IAM["Unified Identity & Policy<br/>(iam: Principal / OIDC / Session / PAT / Quotas / Prefs)"]
        Core["Projects & Action Policy<br/>(projects: AuthorizeActionTx / ApplyTreePatchTx / Notifications)"]
        Collab["Collaboration & History<br/>(collab: CRDT + Tracked + Review + Chat / history / realtime)"]
        Compile["Compile Scheduler & Cache<br/>(compilejobs 8 files + texprofiles + Go WordCount)"]
        Sync["Integrations & Remotes<br/>(integrations + dropboxsync + remotesync + references + gitbridge)"]
        AI["AI Workbench & Error Fixer<br/>(workbench)"]
    end

    PG[("PostgreSQL 17.2<br/>(73 Tables, 00050 + 00051)")]
    CAS[("Sharded CAS Blobstore<br/>(blobstore: &lt;xx&gt;/&lt;sha256&gt;)")]
    Sandbox["Sticky gVisor Containers<br/>(texexec + texlive-full + RO /fontcache)"]
    Ext["External APIs<br/>(GitHub/GitLab/Gitea, Dropbox, Zotero/Mendeley, OpenAI)"]

    Browser <-->|"HTTPS + Socket.IO"| HTTP
    MCP -->|"JSON-RPC"| HTTP
    CLI -->|"SQL + CAS"| PG
    CLI -->|"CAS Blobs"| CAS

    HTTP --> IAM & Core & AI
    IAM --> PG
    Core --> IAM & PG & CAS
    Collab --> Core & IAM & PG
    Compile --> Core & IAM & PG & CAS & Sandbox
    Sync --> Core & IAM & PG & Ext
    AI --> Core & IAM & PG & Ext
```

---

## 2. Internal Package Dependency DAG (V2 — 4 Layers)

Measured graph (`go list -json ./...`): **31 Go packages** total (`cmd/syntrofic-tex`, `cmd/syntrofic-tex-import`, `cmd/syntrofic-tex-import/internal/legacyimport`, `cmd/editor-wasm`, and `27` `internal/*` packages), **`101`** internal-to-internal edges (`135` including `cmd/*`), **0** import cycles, **0** cross-package business SQL violations across 73 tables, and **0** database imports in `internal/webpages`.

```mermaid
flowchart TD
    subgraph L4["L4 Entrypoints & Boundary Layer"]
        App["cmd/syntrofic-tex<br/>(main.go / product.go / worker.go)"]
        ImpCLI["cmd/syntrofic-tex-import<br/>(+ legacyimport)"]
        WASM["cmd/editor-wasm<br/>(Browser Yjs WASM)"]
        Web["internal/webpages<br/>(0 DB Imports)"]
        MCP["internal/projectmcp"]
        Admin["internal/admin<br/>(0 Cross-Package SQL)"]
    end

    subgraph L3["L3 Collaboration, Compile & Sync Services"]
        RT["internal/realtime"]
        Hist["internal/history<br/>(projects.InsertRestoredEntryTx)"]
        Collab["internal/collab<br/>(8 Prod Files: CRDT+Review+Chat)"]
        Compile["internal/compilejobs<br/>(8 Prod Files)"]
        TexExec["internal/texexec"]
        Dropbox["internal/dropboxsync"]
        RemoteSync["internal/remotesync"]
        Refs["internal/references"]
        AI["internal/workbench"]
        Tpl["internal/templates"]
        OpenIn["internal/openin"]
    end

    subgraph L2["L2 Core Domain & Unified Access Policy"]
        Projects["internal/projects<br/>(AuthorizeActionTx + Notifications + 18 Tables)"]
        IAM["internal/iam<br/>(Principal + OIDC + PAT + Prefs + Quotas)"]
        SiteOps["internal/siteops"]
        GitBridge["internal/gitbridge"]
        Integ["internal/integrations"]
        RemoteFiles["internal/remotefiles"]
    end

    subgraph L1["L1 Shared Foundation (Zero Domain Coupling)"]
        PG["internal/postgres<br/>(DBTX / WithTx / AdvisoryLock / Audit)"]
        HTTP["internal/httpapp<br/>(CSRF / DecodeJSONStrict / ConnStats / SourceOffer)"]
        CRDT["internal/crdt<br/>(WASM-Pure Anchors + TextOps)"]
        Blob["internal/blobstore"]
        Prof["internal/texprofiles"]
        Kernel["internal/kernel<br/>(ObjectID / PathUtil / SecretBox / EventSink)"]
        BuildInfo["internal/buildinfo<br/>(Release Script Path)"]
    end

    App --> Admin & MCP & Web & OpenIn & AI & Dropbox & RemoteSync & Refs & TexExec & Compile & RT & Hist & Collab & Projects & Templates & GitBridge & Blob & IAM & HTTP & PG & SiteOps & RemoteFiles & TexProf & BuildInfo
    ImpCLI --> Blob & PG & Projects & Collab & CRDT & IAM & Kernel
    WASM --> CRDT

    Admin --> Dropbox & Hist & HTTP & IAM & Kernel & PG & Projects & Refs & RemoteSync & SiteOps & Tpl & AI
    MCP --> Collab & Compile & CRDT & Hist & IAM & Projects
    Web --> IAM & OpenIn & Projects & RemoteFiles & Tpl

    RT --> Collab & CRDT & IAM & Projects & SiteOps
    Hist --> Collab & HTTP & IAM & Kernel & PG & Projects
    Collab --> CRDT & HTTP & IAM & Kernel & PG & Projects
    Compile --> Blob & HTTP & IAM & Kernel & PG & Projects & Prof
    TexExec --> Compile & Kernel & Projects & Prof

    Dropbox --> GitBridge & HTTP & IAM & Integ & Kernel & PG & Projects
    RemoteSync --> GitBridge & HTTP & IAM & Integ & Kernel & PG & Projects
    Refs --> Compile & HTTP & IAM & Integ & Kernel & PG & Projects & RemoteFiles
    AI --> HTTP & IAM & PG & Projects & RemoteFiles
    Tpl --> HTTP & IAM & Kernel & PG & Projects
    OpenIn --> HTTP & IAM & Projects

    Projects --> Blob & GitBridge & HTTP & IAM & Kernel & PG & Prof
    Integ --> GitBridge & Kernel
    IAM --> HTTP & Kernel & PG
    SiteOps --> HTTP
    GitBridge --> Kernel
    PG --> Kernel
```

---

## 3. PostgreSQL 73-Table Single-Owner Governance Matrix

Every table, view, and helper SQL function in `syntrofic_tex` is exclusively queried by its unique owning package (aside from the offline migration CLI `legacyimport`). Cross-domain reads/writes share transactions via `postgres.DBTX` / `*sql.Tx` and strongly typed domain APIs.

| Unique Owning Package | Tables / Objects | Owned PostgreSQL Objects (`syntrofic_tex.*`, 73 Total) | Cross-Package Interface |
| --- | ---: | --- | --- |
| `internal/postgres` | 1 | `admin_audit_entries` | `RecordAudit`, `QueryAuditCounts`, `QueryAuditRows`, `DeleteAuditEntries` |
| `internal/siteops` | 3 | `site_editor_state`, `site_editor_disconnects`, `system_messages` | `EditorOpen`, `Guard`, system message routes |
| `internal/iam` | 7 | `users`, `sessions`, `login_flows`, `git_access_tokens`, `account_feature_overrides`, `user_preferences`, `user_tutorials` | `Principal`, `LookupProfiles`, `LockActiveUserTx`, `FeaturesForUser`, `SetUserSuspendedTx`, `CredentialRevoker` |
| `internal/projects` | 18 | `projects`, `project_members`, `project_legacy_members`, `project_access_requests`, `project_guest_grants`, `project_invites`, `project_mail_limits`, `project_sharing_links`, `project_legacy_links`, `project_entries`, `project_attachments`, `blobs`, `project_image_retirements`, `project_tags`, `project_tag_members`, `git_project_heads`, `notifications`, `project_notification_preferences` (+ `project_membership_active`) | `AuthorizeActionTx`, `IsActiveMember`, `RestoreTreeTx`, `AdminListProjectsTx`, `AdminGetProjectDetailsTx`, `QueueImageRetirementsTx`, `RegisterBlobReferenceChecker` |
| `internal/collab` | 9 | `document_updates`, `review_threads`, `review_messages`, `review_changes`, `review_tracking_settings`, `history_review_documents`, `history_review_ranges`, `project_chat_messages`, `project_chat_send_limits` | Yjs CRDT docs/cache, tracked changes, review ranges, chat service |
| `internal/history` | 4 | `history_revisions`, `history_entries`, `history_labels`, `legacy_history_authors` | `FirstRevisionTime`, `ListDeletedDocs`, restores via `projects.InsertRestoredEntryTx` & `CommitTreeRestoreTx` |
| `internal/realtime` | 2 | `realtime_cluster_events`, `realtime_tickets` | WebSocket / Socket.IO Hub |
| `internal/compilejobs` | 8 | `compile_builds`, `compile_artifacts`, `compile_auxiliaries`, `document_conversions`, `document_conversion_limits`, `python_runs`, `python_run_files`, `python_run_output` | Compile queue, CAS artifacts, `IsBlobReferenced`, Pandoc & Python tools |
| `internal/remotesync` | 3 | `remote_git_authorizations`, `remote_git_credentials`, `remote_git_projects` | `ListLinkedProviders`, `RevokeUserCredentialsTx` |
| `internal/dropboxsync` | 6 | `dropbox_accounts`, `dropbox_flash`, `dropbox_flows`, `dropbox_jobs`, `dropbox_manual_sync`, `dropbox_projects` | `IsUserLinked`, `RevokeUserCredentialsTx` |
| `internal/references` | 3 | `reference_accounts`, `reference_oauth_requests`, `linked_file_limits` | `ListLinkedProviders`, `RevokeUserCredentialsTx` |
| `internal/templates` | 2 | `templates`, `template_image_refs` | `AdminListTemplatesTx`, `BackfillImageRefs` |
| `internal/openin` | 2 | `open_in_resumes`, `open_in_limits` | `/docs` resume & prefill |
| `internal/workbench` | 2 | `user_ai_access`, `user_ai_usage` | `ReadUserAccess`, `SetUserAccessTx`, `ReadUserUsage`, `ResetUserUsageTx` |
| `internal/projectmcp` | 1 | `project_mcp_limits` | Streamable HTTP MCP gateway (33 tools) |
| `cmd/.../legacyimport` | 2 | `legacy_account_imports`, `legacy_project_imports` | Offline Mongo -> PostgreSQL importer |

---

## 4. Core Hot Paths

### 4.1 Compile, Policy Guard & Pure-Go WordCount Hot Path

```mermaid
sequenceDiagram
    participant Client
    participant IAM as iam (Principal)
    participant Compile as compilejobs
    participant Projects as projects + blobstore
    participant Exec as texexec (Sticky gVisor Pool)

    Client->>IAM: Authenticate Session / Guest / PAT -> Principal
    Client->>Compile: POST /project/{id}/compile
    Compile->>Projects: AuthorizeActionTx(ActionCompile, ProjectShareLock) + Snapshot
    Projects-->>Compile: Snapshot (files + CAS digests)
    Compile->>Compile: Cache Lookup (compile_builds + compile_artifacts)
    alt Cache Miss
        Compile->>Exec: Run(ctx, snapshot, auxiliaries)
        Exec->>Exec: Acquire sticky session:<project>:<compiler>:<image> container
        Exec->>Exec: Stream delta tar (.tex changes + SHA-256 skip) + RO /fontcache
        Exec->>Exec: Run 1-pass fast-path when logs show no rerun/bib/glossaries needed
        Exec-->>Compile: PDF + synctex + chktex + .aux + .fmt cache
        Compile->>Projects: Save artifacts into CAS blobstore + UpsertBlobTx
    end
    Compile-->>Client: {status, outputFiles} (served via blobstore.OpenReadSeeker)

    Client->>Compile: GET /project/{id}/wordcount
    Compile->>Projects: SnapshotForWordCount
    Compile->>Compile: EvalWordCount (pure-Go parser, zero container spawn)
    Compile-->>Client: {texcount}
```

### 4.2 Realtime Editing, CRDT Cache & O(1) History Trigger Path

```mermaid
sequenceDiagram
    participant Client
    participant RT as realtime
    participant Collab as collab (256-doc LRU)
    participant Projects as projects (AuthorizeActionTx)
    participant PG as PostgreSQL 17

    Client->>RT: IssueWS Ticket (in-memory single-node OR DB when CLUSTER=true)
    Client->>RT: JoinDoc(docID)
    RT->>Collab: Load(docID) -> projects.AuthorizeActionTx(ActionView)
    alt Hot Cache Hit
        Collab-->>RT: Cached ygo.Doc snapshot
    else Cache Miss
        Collab->>Projects: ReadDocEntryMeta
        Collab->>PG: Read document_updates
        Collab-->>RT: Rebuilt ygo.Doc (cached in 256-entry LRU)
    end
    RT-->>Client: Initial Yjs state + comments/tracked ranges

    Client->>RT: SubmitOp / Update
    RT->>Collab: CommitUpdate (append incremental row; compact at >32 updates / >64KB)
    Collab->>Projects: WriteMaterializedDocTx + BumpRevisionTx
    Projects->>PG: UPDATE project_entries (1 trigger sets syntrofic_tex.changed_entry_id)
    RT-->>Client: In-memory Socket.IO broadcast (zero outbox INSERT when single-node)
```

---

## 5. Refactoring & Overhaul Evolution Metrics

| Cycle / Milestone | Total Go Packages | Internal Edges (`internal->internal`) | Go Prod Files / LOC | Go Test Files / LOC | Cross-Package SQL Violations | `cmd/syntrofic-tex` Prod LOC | Key Structural Outcomes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| Baseline (Pre-Overhaul Cycles 1–7) | 45 | 152 | — | — | High (untracked) | — | Modularized HTTP/Yjs/gVisor monolith, DB-free `webpages` |
| Phase 1–2 (`1cf859b6ca`) | 45 | — | — | — | — | — | Sticky gVisor session containers, 1-pass TeX fast-path, `.fmt` + RO `/fontcache`, pure-Go `EvalWordCount` |
| Phase 3–4 (`e51c0993b3`) | 45 | — | — | — | — | — | Single-node zero-outbox realtime fast-path, 256-doc CRDT LRU, `O(1)` history trigger, CAS `blobstore` |
| Phase 5 (`dc781e28a8`) | 44 | — | — | — | — | — | Squashed 50 migrations into `00050_baseline_schema.sql`, relocated `legacyimport` |
| Cycle 8 (`f8adacc014`) | 43 | 145 | 223 / 48,555 | 124 / 20,396 | 27 pkgs (55 in `admin`) | 1,210 (18 setters) | `projects` consolidated (`37 -> 14`), `AuthorizeProjectTx`, batch `applyTreePatchTx` |
| **Cycle 9 — V2 (Current)** | **31** (`27 internal + 4 cmd`) | **101** (-30.3%) | **205 / 50,444** | **124 / 20,528** | **0 (73 tables 100% single-owner)** | **1,020 (3 files)** | Unified `kernel`, `postgres.DBTX`/`audit`, `httpapp`, `iam`, `projects.AuthorizeActionTx`, `crdt` (WASM-pure), `collab` (8 files), `compilejobs` (8 files), 0-SQL `admin`, pure-wiring `cmd/syntrofic-tex` |
