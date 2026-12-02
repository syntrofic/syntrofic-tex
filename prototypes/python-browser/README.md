# Go 驱动的 Pyodide 浏览器原型

Go 通过 chromedp 的 DevTools 专用管道启动 Chromium，向浏览器自己的 Web Worker 提供固定 Pyodide 制品和合成样例。样例测试 `js.self`、`Uint8Array`、`pyodide.ffi` 双向调用、顶层 `await`、同源 `fetch` 和 `pyodide.http.pyfetch`、本地普通及 Wasm wheel 加载、虚拟文件写入，以及跨源网络请求被拒。 [chromedp v0.24.2](https://github.com/chromedp/chromedp/tree/v0.24.2) · [Pyodide Python API](https://pyodide.org/en/0.29.3/usage/api/python-api.html)

本机 Chromium 和 ARM64 Linux 的断网 gVisor 容器都使用同一合成样例。Go 掌管 HTTP 夹具、浏览器生命周期和输出校验。Pyodide 的 JS 胶水运行在 Chromium 内，应用进程无需 Node。Wazero 的 WASI 宿主与 Goja 的 ECMAScript VM 缺少 Pyodide 所需的浏览器对象和 Emscripten 桥接。 [wazero](https://github.com/wazero/wazero) · [Goja](https://github.com/dop251/goja) · [Emscripten 运行环境](https://emscripten.org/docs/compiling/Deploying-Pages.html)

原型的权限范围由独立容器和临时浏览器配置决定。远程用户浏览器的会话和跨站访问权限无法从这台沙箱复制。原型通过写文件和返回固定结果验证宿主能力。产品编辑器 Run 使用服务端 CPython。时限、项目快照和 Pyodide 文件见 PLAN.md 的编辑器 Python 运行路径一节。

## 复验

从 npm 的 `pyodide@0.29.3` 包解出 `pyodide.mjs`、`pyodide.asm.js`、`pyodide.asm.wasm`、`pyodide-lock.json` 和 `python_stdlib.zip`。该 npm 包的 SHA-256 为 `924f3167d6bf5e553bda392615eaa82edd82a9cffc32a1cc49853a926b148c5c`。把下面两个发行版文件放在同一目录并校验 SHA-256。 [npm 发行物](https://registry.npmjs.org/pyodide/-/pyodide-0.29.3.tgz) · [Pyodide 发行资产](https://github.com/pyodide/pyodide/releases/tag/0.29.3)

| 文件 | SHA-256 |
| --- | --- |
| `tomli-2.2.1-py3-none-any.whl` | `6c3495c050cb288e13416c75511cb81aed241f5ebd40e637bd7ab02ede8069d4` |
| `xxhash-3.5.0-cp313-cp313-pyodide_2025_0_wasm32.whl` | `2ce8ffb702fb7d67520de4c81c111a3475b2615cab0614969f44dd6aade3878a` |

从本目录执行，`assets` 指向已验证的七个文件。

```sh
go run . -assets /path/to/assets -browser /path/to/chromium
```

Linux 容器的实际验收使用 Debian Bookworm 的 `chromium-headless-shell` `156.0.8078.114-1~deb12u1`。将 Go 探针和 `assets` 置于同一个只读挂载中，镜像以 `65532:65532` 启动。`-inside-gvisor` 适用于外层已有 runsc 限制的测试环境，并关闭 Chromium 的嵌套沙箱。与镜像构建并行时，首次在 45 秒到期，第二次在 120 秒验收时限内通过。产品执行时限仍需用独立基准测量。

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -o /path/to/probe/probe .
docker run --rm --pull=never --runtime=runsc --network=none --read-only \
  --user 65532:65532 --cap-drop=ALL --security-opt no-new-privileges \
  --memory=2g --pids-limit=128 -e HOME=/tmp \
  --tmpfs /tmp:rw,nosuid,nodev,noexec,size=256m,mode=1777 \
  --mount type=bind,source=/path/to/probe,target=/probe,readonly \
  --entrypoint /probe/probe "$CHROMIUM_IMAGE_ID" \
  -assets /probe/assets -browser /usr/bin/chromium-headless-shell -inside-gvisor -timeout 120s
```
