# 中文论文编译沙箱原型

这个本地验收工具用 Ayakaleaf TeX Live 2026.1 编译一个中文论文样例。样例使用 XeLaTeX、CTeX 的 Fandol 字体、BibTeX 参考文献和 SyncTeX。原型会把 PDF、TeX 日志、参考文献及双向定位结果归档，为后续对接上游界面提供产物样本。 [Ayakaleaf TeX Live 镜像](https://github.com/ayaka-notes/texlive-full) · [CTeX](https://ctan.org/pkg/ctex)

## 运行

在本地 Linux 或本地 Linux 虚拟机内运行。安装 Go 1.25 或更新版本，并按 gVisor 文档注册 Docker 的 `runsc` 运行时，使用默认的 `systrap` 平台。Docker Engine 需要支持内存、交换空间、CPU 和进程数限制。rootless Docker 的资源限制依赖 cgroup v2 和 systemd。 [Docker 接入](https://gvisor.dev/docs/user_guide/quick_start/docker/) · [gVisor 平台](https://gvisor.dev/docs/user_guide/platforms/) · [rootless 资源限制](https://docs.docker.com/engine/security/rootless/tips/#limiting-resources)

在本目录预先拉取固定摘要的镜像。GHCR 的该镜像摘要包含 Linux amd64 和 arm64。 对应镜像约 9.3 GB（压缩后），请给下载和解包预留磁盘。

```sh
docker pull ghcr.io/ayaka-notes/texlive-full:2026.1@sha256:78f172648c2740bf9fe838863c2123bb043e4283cc3ec424e77733054dca47aa
go test ./...
go run . -parallel 2
```

每次编译打印耗时，并在 `out/compile-*/` 写出经过检查的产物。查看 `paper.pdf` 中的中文和引用编号，再对照 `paper.log` 与 `synctex-view.txt`、`synctex-edit.txt`。默认每次编译限时 45 秒，可以用 `-timeout` 覆盖。

## 隔离与验收范围

- 每个任务新建一个 `runsc` 容器，使用只读根文件系统、独立只读的输入、无外部网络及独立的可写 tmpfs。容器进程以镜像的 `tex` 用户运行，关闭 TeX shell escape。
- 每个容器限制为 1 核和 512 MiB 内存，交换空间配额为零。Docker 进程配额为 64，计入 gVisor 的宿主任务。工作和临时目录各自限额。宿主侧最多接收 2 MiB 的预定产物，超时或取消时清理容器。
- 运行 `go run . -timeout 1ns` 可以单独验证宿主侧超时处理，预期退出失败且使用本次名称的容器被清理。并行验收使用独立容器、输入目录和产物目录。
- 编译成功要求 PDF、Fandol 字体日志及 BibTeX 结果齐全，并验证 `paper.tex` 与第一页能通过 SyncTeX 双向定位。资源能力以 Docker Engine 报告和容器配置为准，实际 gVisor 行为仍需在目标 Linux 环境运行验收。


## 本地验证记录

2026-12-02 在 Apple Silicon 的 Ubuntu 26.04 本地虚拟机上，gVisor `release-20261123.2` 通过 rootful Docker 的最小容器测试。测试启用了断网、只读根文件系统、低权限用户和 CPU、内存及 PID 限制。相同虚拟机里，rootless Docker 在创建 `runsc` 容器时遇到 systemd 权限错误。

中文论文样例通过原生 TinyTeX 2026 验证，生成了带参考文献的单页 PDF，SyncTeX 可在源码第 9 行与第 1 页之间双向定位。随后在同架构的本地 Ubuntu 虚拟机使用固定摘要的 Ayakaleaf 镜像、rootful Docker 和 `runsc`，通过了两次并行中文样例编译、产物完整性和双向 SyncTeX 校验。正式 Go 执行器也通过了普通与草稿编译。
