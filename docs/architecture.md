# Syntrofic TeX Architecture

> Last synced: Phase 1–6 Architecture Overhaul (Cycle 8). All metrics below are measured directly from `go list -json ./...`, Go source line counts, and `internal/postgres/migrations`.

## 1. System Overview

Syntrofic TeX consolidates Ayakaleaf Pro (`pro-v6.3.4`) into a single Go monolith backed by PostgreSQL 17, a local sharded content-addressable `blobstore`, an in-browser Go WASM Yjs client (`cmd/editor-wasm`), and rootless Docker + gVisor (`runsc`) TeX sandboxes (`internal/texexec`).

```mermaid
flowchart LR
    Browser["Browser SPA + Yjs WASM<br/>(cmd/editor-wasm)"]
    MCP["MCP Clients<br/>(HTTP Bearer / PAT)"]
    CLI["Offline Importer<br/>(cmd/syntrofic-tex-import)"]

    subgraph Monolith["cmd/syntrofic-tex (Single Go Binary)"]
        HTTP["HTTP Router & Middleware<br/>(httpapp / auth / webpages)"]
        RT["Realtime Socket.IO Hub<br/>(realtime + in-memory single-node fast-path)"]
        Collab["Collaboration & Review<br/>(collaboration + annotations + history)"]
        Core["Projects & Snapshots<br/>(projects: Tree, Batch Patch, Sharing, Lifecycle)"]
        Compile["Compile Scheduler & Cache<br/>(compilejobs + texprofiles + pure-Go wordcount)"]
        Sync["Integrations & Remotes<br/>(integrations + dropboxsync + remotesync + references + gitbridge)"]
        AI["AI Workbench & Error Fixer<br/>(workbench)"]
    end

    PG[("PostgreSQL 17.2<br/>(00050 baseline + 00051 blobstore/slim-compile)")]
    CAS[("Sharded CAS Blobstore<br/>(blobstore: <xx>/<sha256>)")]
    Sandbox["Sticky gVisor Containers<br/>(texexec + texlive-full + RO /fontcache)"]
    Ext["External APIs<br/>(GitHub/GitLab/Gitea, Dropbox, Zotero/Mendeley, OpenAI)"]

    Browser <-->|"HTTPS + Socket.IO"| HTTP
    Browser <-->|"WS / Ticket Auth"| RT
    MCP -->|"JSON-RPC"| HTTP
    CLI -->|"SQL + CAS"| PG
    CLI -->|"CAS Blobs"| CAS

    HTTP --> Core
    HTTP --> AI
    RT <--> Collab
    Collab --> Core
    Collab --> PG
    Core --> PG
    Core --> CAS
    Compile --> Core
    Compile --> CAS
    Compile --> Sandbox
    Sync --> Core
    Sync --> Ext
    AI --> Core
    AI --> Ext
```

---

## 2. Internal Package Dependency DAG

Measured graph (`go list -json ./...`): **43 Go packages** total (`cmd/syntrofic-tex`, `cmd/syntrofic-tex-import`, `cmd/editor-wasm`, `cmd/syntrofic-tex-import/internal/legacyimport`, and `39` `internal/*` packages), **145** internal-to-internal edges (`181` including `cmd/*`), **0** import cycles, and **0** database imports in `internal/webpages`.

```mermaid
flowchart TD
    %% Entrypoints
    App["cmd/syntrofic-tex"]
    ImpCLI["cmd/syntrofic-tex-import"]
    ImpInt["cmd/.../internal/legacyimport"]

    %% Surface & Feature Layer
    Admin["internal/admin"]
    ProjMCP["internal/projectmcp"]
    Web["internal/webpages<br/>(incl. Learn Wiki, DB-free)"]
    OpenIn["internal/openin"]
    AI["internal/workbench<br/>(incl. Error Assistant)"]
    Prefs["internal/preferences"]
    Templates["internal/templates"]

    %% Realtime, Collaboration & History
    RT["internal/realtime"]
    Hist["internal/history"]
    Annot["internal/annotations"]
    Chat["internal/chat"]
    Collab["internal/collaboration"]
    RevHist["collaboration/reviewhistory"]
    Tracked["collaboration/tracked"]
    Anchors["collaboration/anchors"]
    TextOps["collaboration/textops"]

    %% Compile & Sandbox
    TexExec["internal/texexec"]
    Compile["internal/compilejobs"]
    TexProf["internal/texprofiles"]

    %% External Sync & Git
    Dropbox["internal/dropboxsync"]
    RemoteSync["internal/remotesync"]
    Refs["internal/references"]
    Integ["internal/integrations<br/>(OAuth, SealJSON, AdvisoryLock, MergeTree)"]
    GitAccess["internal/gitaccess"]
    GitBridge["internal/gitbridge"]
    RemoteFiles["internal/remotefiles"]

    %% Core Domain & Persistence
    Projects["internal/projects<br/>(14 consolidated files + batch applyTreePatchTx)"]
    Postgres["internal/postgres<br/>(WithTx / ExecTx / WithReadTx)"]

    %% Auth, HTTP & Site Ops
    Auth["internal/auth"]
    HTTPApp["internal/httpapp"]
    Notif["internal/notifications"]
    SiteOps["internal/siteops"]
    ConnStats["internal/connstats"]
    SrcOffer["internal/sourceoffer"]

    %% Zero-dependency Foundation Leaves
    Blob["internal/blobstore"]
    Path["internal/pathutil"]
    Secret["internal/secretbox"]
    ObjID["internal/objectid"]
    AcctFeat["internal/accountfeatures"]
    BuildInfo["internal/buildinfo"]

    %% Wiring edges
    App --> Admin & ProjMCP & Web & OpenIn & AI & Dropbox & RemoteSync & Refs & TexExec & Compile & RT & Hist & Annot & Chat & Collab & Projects & Postgres & Templates & GitAccess & GitBridge & Blob & Notif & Prefs & Auth & HTTPApp & SiteOps & ConnStats & SrcOffer & AcctFeat & BuildInfo & RemoteFiles & TexProf
    ImpCLI --> ImpInt & Blob & Postgres & Projects
    ImpInt --> Projects & Collab & Tracked & Anchors & TextOps & Prefs & ObjID & AcctFeat

    %% Key domain edges
    Admin --> Projects & Postgres & Auth & HTTPApp & Hist & Templates & AI & SiteOps & ConnStats & AcctFeat & ObjID
    ProjMCP --> Projects & Collab & Anchors & Annot & Chat & Hist & Compile & GitAccess
    Web --> OpenIn & Prefs & Projects & Templates & Auth & RemoteFiles
    OpenIn --> Projects & Auth & HTTPApp
    AI --> Projects & Postgres & Auth & HTTPApp & RemoteFiles
    Templates --> Projects & Postgres & Auth & HTTPApp & ObjID

    RT --> Collab & Tracked & TextOps & Annot & Projects & Auth & SiteOps
    Hist --> Annot & RevHist & Projects & Auth & Path & AcctFeat
    Annot --> Collab & RevHist & Tracked & Anchors & Projects & Postgres & Auth & ObjID & AcctFeat
    Chat --> Projects & Auth & ObjID

    Collab --> RevHist & Tracked & TextOps & Projects
    RevHist --> Tracked & Anchors
    Tracked --> Anchors & TextOps

    TexExec --> Compile & Projects & Path & TexProf
    Compile --> Projects & Blob & Auth & HTTPApp & Path & TexProf & AcctFeat & ObjID

    Dropbox --> Integ & Projects & GitBridge & Postgres & Auth & HTTPApp & Path & Secret & AcctFeat
    RemoteSync --> Integ & GitBridge & Postgres & Auth & HTTPApp & Secret & AcctFeat & ObjID
    Refs --> Integ & Projects & Compile & Postgres & Auth & HTTPApp & Secret & AcctFeat & RemoteFiles
    Integ --> GitBridge & Secret
    GitBridge --> Path & ObjID
    GitAccess --> Postgres & Auth & HTTPApp & AcctFeat & ObjID

    Projects --> Postgres & Blob & GitBridge & Auth & Path & Secret & TexProf & AcctFeat & ObjID
    Postgres --> ObjID
    Auth --> HTTPApp & ConnStats
    HTTPApp --> ConnStats & SrcOffer
```

---

## 3. Core Hot Paths

### 3.1 Compile & Pure-Go WordCount Hot Path

```mermaid
sequenceDiagram
    participant Client
    participant Compile as compilejobs
    participant Projects as projects + blobstore
    participant Exec as texexec (Sticky gVisor Pool)

    Client->>Compile: POST /project/{id}/compile
    Compile->>Projects: AuthorizeProjectTx(ProjectShareLock) + Load Snapshot
    Projects-->>Compile: Snapshot (files + CAS digests)
    Compile->>Compile: Cache Lookup (compile_builds + compile_artifacts)
    alt Cache Miss
        Compile->>Exec: Run(ctx, snapshot, auxiliaries)
        Exec->>Exec: Acquire sticky session:<project>:<compiler>:<image> container
        Exec->>Exec: Stream delta tar (.tex changes + SHA-256 skip) + RO /fontcache
        Exec->>Exec: Run 1-pass fast-path when logs show no rerun/bib/glossaries needed
        Exec-->>Compile: PDF + synctex + chktex + .aux + .fmt cache
        Compile->>Projects: Save build artifacts into CAS blobstore + compile_builds
    end
    Compile-->>Client: {status, outputFiles} (served via blobstore.OpenReadSeeker -> sendfile)

    Client->>Compile: GET /project/{id}/wordcount
    Compile->>Projects: SnapshotForWordCount
    Compile->>Compile: EvalWordCount (pure-Go parser, zero container spawn)
    Compile-->>Client: {texcount}
```

### 3.2 Realtime Editing, CRDT Cache & O(1) History Trigger Path

```mermaid
sequenceDiagram
    participant Client
    participant RT as realtime
    participant Collab as collaboration (256-doc LRU)
    participant PG as PostgreSQL 17

    Client->>RT: IssueWS Ticket (in-memory single-node OR DB when CLUSTER=true)
    Client->>RT: JoinDoc(docID)
    RT->>Collab: Load(docID)
    alt Hot Cache Hit
        Collab-->>RT: Cached ygo.Doc snapshot
    else Cache Miss
        Collab->>PG: Read project_entries + incremental document_updates
        Collab-->>RT: Rebuilt ygo.Doc (cached in 256-entry LRU)
    end
    RT-->>Client: Initial Yjs state + comments/tracked ranges

    Client->>RT: SubmitOp / Update
    RT->>Collab: CommitUpdate (append incremental row; compact at >32 updates / >64KB)
    Collab->>PG: UPDATE project_entries (1 trigger sets syntrofic_tex.changed_entry_id)
    RT-->>Client: In-memory Socket.IO broadcast (zero outbox INSERT when single-node)
```

---

## 4. Refactoring & Overhaul Evolution Metrics

| Cycle / Milestone | Total Go Packages | Internal Edges (`internal->internal`) | Go Prod Files / LOC | Go Test Files / LOC | `internal/projects` Prod Files | DB Migration Files | Key Structural Outcomes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| Baseline (Pre-Overhaul Cycles 1–7) | 45 | 152 | — | — | 36 | 51 (`00001..00051`) | Modularized HTTP/Yjs/gVisor monolith, DB-free `webpages` |
| Phase 1–2 (`1cf859b6ca`) | 45 | — | — | — | 36 | 51 | Sticky gVisor session containers, 1-pass TeX fast-path, `.fmt` + RO `/fontcache`, pure-Go `EvalWordCount`, removed dead job queue |
| Phase 3–4 (`e51c0993b3`) | 45 | — | — | — | 36 | 52 (`00051` CAS + slim compile) | Single-node zero-outbox realtime fast-path, 256-doc CRDT LRU cache, `O(1)` history trigger, unified CAS `blobstore` replacing `imagestore` |
| Phase 5 (`dc781e28a8`) | 44 | — | — | — | 36 | 2 (`00050`, `00051`) | Squashed 50 migrations into `00050_baseline_schema.sql` with catalog parity, relocated `legacyimport` under `cmd/syntrofic-tex-import` |
| **Phase 6 (Cycle 8 Current)** | **43** | **145** | **223 / 48,555** | **124 / 20,396** | **14** | **2 (`00050`, `00051`)** | Added shared `pathutil`, `postgres` tx helpers, `AuthorizeProjectTx`, batch `applyTreePatchTx`, `integrations` (`NoRedirectClient`, `SealJSON`, `MergeTree`), consolidated `projects` (`37 -> 14` files) & merged `errorassistant`, `reviewhistory`, `learn` |
