# 部署与回滚

在目标机器上运行 `scripts/build-release.sh` 生成的发布目录。校验和未通过的目录不能部署。`migrate` 只应用向前的迁移。回滚时停止进程，换回上一份 `syntrofic-tex` 和上一份前端目录，并从这次迁移前的备份恢复数据库。

仓库根目录的 `docker-compose.yml` 启动 `sharelatex/sharelatex`、MongoDB 和 Redis。不要用它部署这个 Go 产品。Overleaf 的 GHCR 镜像也不用于这个产品。

产物字段和可重复构建条件写在 [发布包](../backend/README.md#发布包)。

## 接受发布包

在仓库根目录生成发布目录。

```sh
./scripts/build-release.sh
```

核对校验和。失败时不要复制该目录。

```sh
./scripts/verify-release.sh
```

脚本读取 `manifest.json` 的 `artifacts`。它计算每个 `path` 的 SHA-256，再与对应的 `sha256` 比较。文件缺失或 SHA-256 不一致时，退出码为 1。参数是发布目录。省略参数时，目录规则与 `scripts/build-release.sh` 相同，默认 `dist/release`。脚本需要 `python3`。

在运行二进制的机器上执行 `syntrofic-tex version`。输出必须与 `manifest.json` 的 `revision` 相同。`git_dirty` 为 true 时，修订号以 `-dirty` 结尾。不要把这种目录复制到 RackNerd。

复制时保留 `syntrofic-tex` 的可执行权限。目录中的四个文件是 `syntrofic-tex`、`frontend.tar.gz`、`source.tar.gz` 和 `manifest.json`。

## 解压前端

`frontend.tar.gz` 中的路径相对于前端构建目录。将归档解压到空目录，并把该目录的绝对路径赋给 `SYNTROFIC_TEX_FRONTEND_DIR`。`serve` 从这里读取页面和静态资源。下面的路径是示例。

```sh
mkdir -p /srv/syntrofic-tex/current/frontend
tar -xzf frontend.tar.gz -C /srv/syntrofic-tex/current/frontend
export SYNTROFIC_TEX_FRONTEND_DIR=/srv/syntrofic-tex/current/frontend
```

保留上一份前端目录，回滚时还要使用它。

## 迁移并启动

准备一个独立的 PostgreSQL 数据库，并把连接串写入 `SYNTROFIC_TEX_DATABASE_URL`。`migrate`、`serve`、`worker` 和 `all` 都使用这个变量。登录、分享和编译用的其他变量见 [本机启动产品路由](../backend/README.md#本机启动产品路由)。

若目标机器上已有本产品的进程，先停止 `serve` / `worker`（或单进程 `all`）。进程在收到 SIGINT 或 SIGTERM 后退出。`serve` / `all` 最多用 10 秒关闭已经接受的 HTTP 连接，并在同一生命周期内等待内嵌 River worker 优雅停机。

停止之后再执行迁移。`migrate` 先应用尚未执行的 Goose 向上迁移，再按顺序应用 River 向上迁移。没有向下迁移。运行超过 5 分钟会超时失败。迁移角色要能创建 schema 和 Goose 版本表。

```sh
./syntrofic-tex migrate
```

`migrate` 以退出码 0 结束后，可按以下两种模式之一启动：

1. **双进程拆分模式**（适合独立扩展 Web 与编译调度节点）：

```sh
./syntrofic-tex serve
./syntrofic-tex worker
```

2. **单进程合并模式**（适合轻量 VPS / 1–2 GB 内存部署，减少一个 Go 运行时与数据库连接池开销，并启用进程内 `<1ms` 编译/工具/Python 唤醒）：

```sh
./syntrofic-tex all
# 或在 serve 上设置 SYNTROFIC_TEX_EMBED_WORKER=true ./syntrofic-tex serve
```

`serve` 与 `all` 默认监听 `127.0.0.1:8080`。`SYNTROFIC_TEX_ADDR` 可改监听地址。`worker` 与 `all` 通过纯 Go Docker Engine Unix Socket 客户端连接本机 Docker（默认 `/var/run/docker.sock`，设置 `SYNTROFIC_TEX_DOCKER_SOCKET` 必须为绝对路径）。可通过 `SYNTROFIC_TEX_DB_MAX_OPEN_CONNS`（默认 `16`）和 `SYNTROFIC_TEX_DB_MAX_IDLE_CONNS`（默认 `4`）调节 PostgreSQL 连接池上限，配置 `GOMEMLIMIT`（例如 `GOMEMLIMIT=384MiB`）约束小内存主机上的 Go 堆峰值；多用户并发沙箱可通过 `SYNTROFIC_TEX_WARM_POOL_SIZE`（默认 `1`）、`SYNTROFIC_TEX_SESSION_POOL_SIZE`（项目粘性热会话池上限，默认 `4`）、`SYNTROFIC_TEX_SESSION_IDLE_SECONDS`（热会话空闲回收秒数，默认 `90`）、`SYNTROFIC_TEX_SANDBOX_MEMORY_MB`（标准 TeX 默认 `512`）、`SYNTROFIC_TEX_SANDBOX_HEAVY_MEMORY_MB`（XeLaTeX/LuaLaTeX/Python 默认 `768`）、`SYNTROFIC_TEX_MIN_FREE_MEMORY_MB`（自适应并发最低预留空闲内存，默认 `256`）与 `SYNTROFIC_TEX_FONT_CACHE_DIR`（默认 `$TMPDIR/syntrofic-tex-fontcache`，仅 LuaLaTeX 只读挂载）按主机资源调优。

沙箱运行时默认强制使用 gVisor `runsc`（不可跨项目复用会话容器）；可在 `/etc/docker/daemon.json` 为 `runsc` 附加 `"runtimeArgs": ["--platform=systrap", "--file-access=exclusive"]` 加速只读镜像树访问。仅在完全受信任的个人或内网低配设备上，若确认不需要 gVisor 内核隔离，可显式设置 `SYNTROFIC_TEX_SANDBOX_RUNTIME=runc` 并同时设置 `SYNTROFIC_TEX_ALLOW_UNSANDBOXED_RUNC=true` 切换为标准容器运行时。

使用 systemd 时可安装 `deploy/systemd/syntrofic-tex.service` + `deploy/systemd/syntrofic-tex-worker.service`（双进程），或安装 `deploy/systemd/syntrofic-tex-all.service`（单进程合并模式）。特别注意：`worker` 与 `all` 单元**不能**开启 `PrivateTmp`——compile worker 把编译输入暂存在临时目录并 bind mount 进 Docker 沙箱，私有 `/tmp` 命名空间会让 Docker 守护进程看不到这些文件，表现为每次编译都报 `compile executor temporarily unavailable`。

Poppler 和 PNG 转换镜像在部署机器上本地构建。`manifest.json` 不记录这两份镜像的摘要。

## 检查健康状态

向 `serve` 的监听地址发请求。监听地址不是默认值时，把下面命令里的地址改成 `SYNTROFIC_TEX_ADDR`。

```sh
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/healthz
curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:8080/readyz
```

`GET /healthz` 返回 204 表示 HTTP 进程存活。`GET /readyz` 在 PostgreSQL 可连接时返回 204。连接串缺失、连接失败，或 2 秒内没有完成检查时，返回 503。两次结果都是 204 后，启动完成。

## 提供对应源码

Syntrofic TeX 是 Ayakaleaf Pro pro-v6.3.4 的修改版本。两者都使用 AGPL-3.0。上游许可证在 `source.tar.gz` 的 `LICENSE` 中。上游树是 https://github.com/ayaka-notes/ayakaleaf-pro/tree/pro-v6.3.4 。

`scripts/archive-source.sh` 生成 `source.tar.gz`。`scripts/build-release.sh` 会调用它，并把归档放进发布目录。归档包含这次构建使用的 Go 源码，以及 `backend/frontend/build.sh` 复制的前端源码。归档不包含 `node_modules`。归档内的 `REVISION` 与 `manifest.json` 的 `revision` 相同。

启动 `serve` 前，把该归档的绝对路径写入 `SYNTROFIC_TEX_SOURCE_ARCHIVE`。进程启动时核对 `REVISION` 与二进制内的修订号。两者不一致时，`serve` 退出。未设置该变量时，`serve` 仍会启动，下面两个地址返回 404。

```sh
export SYNTROFIC_TEX_SOURCE_ARCHIVE=/srv/syntrofic-tex/current/source.tar.gz
./syntrofic-tex serve
```

```sh
curl -fsS http://127.0.0.1:8080/legal/source
curl -fsS -o syntrofic-tex-source.tar.gz http://127.0.0.1:8080/source.tar.gz
```

`GET /legal/source` 返回纯文本，说明修改关系和源码地址。`GET /source.tar.gz` 以只读方式返回归档。回滚到上一份二进制时，把 `SYNTROFIC_TEX_SOURCE_ARCHIVE` 改到那一份发布目录里的 `source.tar.gz`。

## 备份已迁移的数据库

停止 `serve` 和 `worker`（若使用本地 `s3lite` 数据目录也一并停止）后再备份。数据库、S3/`s3lite` 对象存储数据目录（或由外部 S3 快照备份时传 `-`）和 Git Bridge 目录要来自同一次停止后的实例。

`pg_dump` 和 `pg_restore` 的主版本要与这台 PostgreSQL 相同，并且都在 `PATH` 里。

备份目录包含：`database.dump`（自定义格式转储）、`image-objects`（未传 `-` 时的本地 S3/`s3lite` 或 `SYNTROFIC_TEX_IMAGE_STORE_DIR` 目录内容）、`git-bridge`（`SYNTROFIC_TEX_GIT_BRIDGE_DIR` 的内容）和 `source-identity`（记录源库的主机、端口和库名）。

```sh
export SYNTROFIC_TEX_DATABASE_URL='postgres://USER@127.0.0.1:5432/DATABASE?sslmode=disable'
./scripts/backup-instance.sh /srv/syntrofic-tex/backups/before-migrate /srv/s3lite/data "$SYNTROFIC_TEX_GIT_BRIDGE_DIR"
```

上面的路径是示例。脚本执行的转储命令是：

```sh
pg_dump --format=custom --no-owner --no-privileges --file database.dump
```

连接参数来自 `SYNTROFIC_TEX_DATABASE_URL`。用 Unix socket 时，把 socket 目录放在 `host` 查询参数里，例如 `postgres://USER@/DATABASE?host=/var/run/postgresql&port=5432&sslmode=disable`。脚本再把两个目录的内容复制进备份目录，包含子目录和点文件。验收步骤见 [PostgreSQL 备份恢复验收](../backend/README.md#postgresql-备份恢复验收)。

## 恢复到第二个数据库

在同一主版本的 PostgreSQL 上创建一个空数据库，并把 `SYNTROFIC_TEX_DATABASE_URL` 指到它。目标库不能已经包含 `syntrofic_tex` schema。主机、端口和库名都与 `source-identity` 相同时，脚本拒绝恢复。

两个目标目录必须已经存在，而且是空的。

```sh
export SYNTROFIC_TEX_DATABASE_URL='postgres://USER@127.0.0.1:5432/RESTORED?sslmode=disable'
mkdir -p /srv/syntrofic-tex/restored/s3lite-data /srv/syntrofic-tex/restored/git-bridge
./scripts/restore-instance.sh /srv/syntrofic-tex/backups/before-migrate /srv/syntrofic-tex/restored/s3lite-data /srv/syntrofic-tex/restored/git-bridge
```

脚本执行的恢复命令是：

```sh
pg_restore --exit-on-error --no-owner --no-privileges --dbname RESTORED database.dump
```

`RESTORED` 是连接串里的库名。恢复成功后，脚本把 `image-objects` 和 `git-bridge` 复制到两个空目录（若使用外部 S3 快照则传 `-` 并单独恢复桶数据）。然后把 `SYNTROFIC_TEX_GIT_BRIDGE_DIR` 改为恢复出来的 Git Bridge 目录，并让 `s3lite`（或 `SYNTROFIC_TEX_S3_*` / `SYNTROFIC_TEX_IMAGE_STORE_DIR`）指向恢复出来的对象存储数据。

恢复失败时，删掉这个目标库，清空两个目标目录，再建一个空库，然后重新执行脚本。

## 回滚

替换正在运行的发布目录之前，保留上一份已通过校验和的发布目录、上一份前端解压目录，以及这次 `migrate` 之前的备份。按 [备份已迁移的数据库](#备份已迁移的数据库) 保存数据库、图片对象目录和 `SYNTROFIC_TEX_GIT_BRIDGE_DIR`。

先把这份备份恢复到第二个数据库和两份空目录。再把连接串和两个目录指到恢复结果。然后启动上一份二进制。已执行的迁移不能退回。

1. 停止当前的 `serve` 和 `worker`。
2. 用 `scripts/restore-instance.sh` 把这次迁移前的备份恢复到另一个数据库、一个空的 S3/`s3lite` 数据目录（或外部 S3 传 `-` 并同步恢复桶对象）和一个空的 Git Bridge 目录。
3. 把 `SYNTROFIC_TEX_DATABASE_URL`、`SYNTROFIC_TEX_GIT_BRIDGE_DIR` 以及 `s3lite` / `SYNTROFIC_TEX_S3_*` 改到恢复结果。
4. 将 `SYNTROFIC_TEX_FRONTEND_DIR` 设为上一份前端目录的绝对路径。
5. 用上一份发布目录里的 `syntrofic-tex` 启动 `serve` 和 `worker`。把 `SYNTROFIC_TEX_SOURCE_ARCHIVE` 指向上一份目录里的 `source.tar.gz`。
6. 再次请求 `/healthz` 和 `/readyz`。两者都应返回 204。

恢复之后，可以再用上一份二进制执行 `migrate`。已经存在的迁移不会撤销。不要用新发布目录里的二进制迁移已恢复的数据库。

## RackNerd

RackNerd 只接收校验和已经通过、并且 `git_dirty` 不为 true 的发布目录。操作员自行复制。没有推送脚本。不要自动上传。
