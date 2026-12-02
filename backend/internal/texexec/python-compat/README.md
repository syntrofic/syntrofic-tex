# Python 兼容镜像

镜像预装 Ayakaleaf Pro `pro-v6.3.4` 中常用的 Pyodide 科学计算包的原生 Linux 对应版本。NumPy、SciPy、pandas 和其余直接依赖见 `requirements.in`。Matplotlib 采用提供 Python 3.13 Linux wheel 的 3.9.2。OpenCV 和 XGBoost 使用无界面和仅 CPU 的发行包，导入名称分别为 `cv2` 和 `xgboost`。

在本地 Linux 构建与 worker 架构一致的镜像，使用 Docker 返回的不可变镜像 ID。`linux/amd64` 和 `linux/arm64` 共用已锁定的 wheel 版本和 SHA-256。

```sh
# 从本目录执行，按 worker 架构调整 --platform。
docker build --platform linux/arm64 -t syntrofic-python-compat:3.13 .
export SYNTROFIC_TEX_PYTHON_IMAGE="$(docker image inspect --format '{{.Id}}' syntrofic-python-compat:3.13)"
```

构建的 `wheelhouse` 阶段从 PyPI 获取锁定的 wheel。最终阶段在 BuildKit 的 `--network=none` 中校验哈希、离线安装并运行 `pip check`。运行时继续使用 Go、River 和断网 gVisor 沙箱。科学包验收包含 NetCDF、HDF5、GeoJSON、图像滤波、Arrow、PDF 和图表。浏览器环境专有的 `js`、`pyodide.ffi` 和 `pyodide.http` 需要浏览器宿主，详见[隔离运行原型](../../../../prototypes/python-browser/README.md)。

构建后可在断网容器用 `smoke.py` 验证包导入、PDF 和图表生成，并检查常见数据类型行为。在安装了 `runsc` 的 worker 主机还可以运行 `TestCompatiblePythonImage`，将 `SYNTROFIC_TEX_TEST_PYTHON_COMPAT_IMAGE` 设为镜像 ID，并指定 `SYNTROFIC_TEX_TEST_DOCKER_SOCKET`。

```sh
docker run --rm -i --pull=never --runtime=runsc --network=none --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,nodev,size=32m \
  -e MPLBACKEND=Agg -e MPLCONFIGDIR=/tmp -e OPENBLAS_NUM_THREADS=1 \
  --entrypoint python3 "$SYNTROFIC_TEX_PYTHON_IMAGE" -I -B - < smoke.py
```

更新包时用 uv 0.9.0 分别将 `--python-platform` 设为 `x86_64-manylinux_2_28` 和 `aarch64-manylinux_2_28`，确认两边解析结果相同，再更新共享锁文件。

```sh
uv pip compile --python-version 3.13.14 --python-platform x86_64-manylinux_2_28 \
  --index-url https://pypi.org/simple --only-binary=:all: --generate-hashes \
  --no-header --output-file requirements.txt requirements.in
```

## 上游包盘点

[pyodide-packages.csv](pyodide-packages.csv) 记录原版锁文件的全部 375 条记录。每行包含上游安装件及 SHA-256、导入名、原生候选 wheel 及 SHA-256。npm 的 `pyodide@0.29.3` 与该版本 CDN 发布的锁文件字节相同。两份锁文件内的 `info.version` 为 `0.28.0.dev0`，Python 版本为 `3.13.2`。 [Ayakaleaf Pro 固定版本](https://github.com/ayaka-notes/ayakaleaf-pro/blob/pro-v6.3.4/services/web/scripts/fetch-pyodide-packages.mjs#L17-L33) · [Pyodide 0.29.3](https://github.com/pyodide/pyodide/releases/tag/0.29.3)

| 结果 | 数量 |
| --- | ---: |
| 两种架构选中同一通用 wheel | 125 |
| AMD64 和 ARM64 均有候选 wheel，至少一个为原生二进制 | 112 |
| 只有 AMD64 有候选 wheel | 18 |
| 有同版本 PyPI 发布，缺少符合条件的 wheel | 27 |
| PyPI 缺少锁定版本 | 2 |
| 标准库组件 | 6 |
| Wasm 共享运行库 | 12 |
| 依赖 Pyodide 宿主的 Python 包 | 3 |
| 测试和示例 | 70 |

候选文件须符合 CPython 3.13.14 的 `Requires-Python` 和 ABI，并为通用 wheel 或声明 glibc ≤ 2.36 的 `manylinux` wheel。每种架构依次按解释器和平台标签优先级、文件名选择证据。盘点范围是固定版本的单包制品，依赖解析、原生系统库、联网能力和 SDL 等浏览器行为需另行验证。`asciitree`、`atomicwrites`、`peewee`、`screed` 和 `vrplib` 的 Pyodide 制品采用通用 wheel 格式，可从目录的上游制品列定位；两种架构的候选列只采纳 PyPI 发布物。 [PyPI JSON API](https://docs.pypi.org/api/json/) · [PyPA wheel 兼容性规范](https://packaging.python.org/en/latest/specifications/platform-compatibility-tags/)

在本目录用固定 npm 发行物中的锁文件重新生成盘点。首次运行读取 PyPI 元数据，后续加 `--offline` 可从缓存重现同一份结果。

```sh
uv run --with packaging==25.0 python audit.py /path/to/pyodide-lock.json \
  --cache /path/to/pypi-metadata > pyodide-packages.csv
```
