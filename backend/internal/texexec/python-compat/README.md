# Python 兼容镜像

镜像预装 Ayakaleaf Pro `pro-v6.3.4` 中常用的 Pyodide 科学计算包的原生 Linux 对应版本。NumPy、SciPy、pandas 和其余直接依赖见 `requirements.in`。Matplotlib 采用提供 Python 3.13 Linux wheel 的 3.9.2。OpenCV 和 XGBoost 使用无界面和仅 CPU 的发行包，导入名称分别为 `cv2` 和 `xgboost`。

在本地 Linux 构建与 worker 架构一致的镜像，使用 Docker 返回的不可变镜像 ID。`linux/amd64` 和 `linux/arm64` 共用已锁定的 wheel 版本和 SHA-256。

```sh
# 从本目录执行，按 worker 架构调整 --platform。
docker build --platform linux/arm64 -t syntrofic-python-compat:3.13 .
export SYNTROFIC_TEX_PYTHON_IMAGE="$(docker image inspect --format '{{.Id}}' syntrofic-python-compat:3.13)"
```

构建的 `wheelhouse` 阶段从 PyPI 获取锁定的 wheel，并从 `lock-wheels/` 取五份锁文件 wheel。最终阶段在 BuildKit 的 `--network=none` 中校验哈希、离线安装并运行 `pip check`。运行时继续使用 Go、River 和断网 gVisor 沙箱。科学包验收包含 NetCDF、HDF5、GeoJSON、Shapefile、图像滤波、Arrow、PDF、图表、Altair 图规格、误差传递、物理单位、自动微分和 GLPK 线性规划。验收还覆盖仿射变换、Bokeh 数据列、HTML 清理、HTML5 解析、CSS 选择、语法高亮、严格 YAML、JSON Patch、正则分词、本地 Iris 数据、瓦片地址、LRU 缓存和磁盘缓存。浏览器环境专有的 `js`、`pyodide.ffi` 和 `pyodide.http` 需要浏览器宿主，详见[隔离运行原型](../../../../prototypes/python-browser/README.md)。

验收还检查 HTTP 请求构造、FastAPI 路由、Pydantic 校验、Argon2 口令、IPython 单元格、pytest、Jedi 补全、idna 编码和 SPICE 网表。`pytest-httpx` 0.30.0 要求 `httpx` 0.27，与锁定的 `httpx` 0.28.1 冲突，所以没有安装。`python-magic` 0.4.27 在导入时加载 `libmagic.so.1`。基础镜像里没有这个库，所以没有安装。

这一批加入双架构原生科学和数据轮子。验收覆盖 Blosc2 数组、ZFP 和 Zstandard 压缩、Parquet、H3 网格、多边形面积、HiGHS 和 Clarabel 求解、FLINT 整数、igraph 和 rustworkx 图、iminuit 拟合、CoolProp 沸点、healpy 像素、APSW、SQLAlchemy 和 Calamine 工作表。`blosc2` 带入 `numexpr` 2.14.2 和 `ndindex` 1.10.1。`sqlalchemy` 带入 `greenlet` 3.5.6。`lightgbm` 4.6.0 的 wheel 在加载时需要系统里的 `libgomp.so.1`。基础镜像没有这个库，所以没有安装。`casadi` 3.7.0 的 wheel 还需要 `libgfortran.so.5`，以及 `libknitro.so`、`libsnopt7.so`、`libworhp.so`、`libmx.so` 和 `libmex.so`。这些库不在 wheel 里。`opencv-python` 4.11.0.86 需要 `libGL.so.1`。镜像继续使用已安装的 `opencv-python-headless`。`soundfile` 0.12.1 在 ARM64 上的候选文件是 `soundfile-0.12.1-py2.py3-none-any.whl`。纯 Python wheel 在导入时加载 `libsndfile`。`pygame-ce` 2.5.6.dev2 的 wheel 需要 `libglib-2.0.so.0` 和 `libgthread-2.0.so.0`。`pyxel` 1.9.10 需要 `libSDL2-2.0.so.0`。基础镜像没有这些库，所以没有安装。

第二批加入 40 个双架构原生包。验收覆盖 audioop 倍增、Awkward 内核、bcrypt 校验、Brotli 和 LZ4 往返、Clingo 事实、coverage 启停、CRC32C、AES-GCM、CSS 内联、CVXPY 线性规划、FastCan 选列、libcst 赋值、mmh3、MultiDict、mypy 变量节点、nh3 清理、pcodec 整数列、HEIF 打开器、cached_property、空 CDF 往返、PyCryptodome、pyinstrument 输出、PyNaCl、pysam 参考序列、XIRR、rateslib 的 Dual、River 线性回归、Robot Raconteur 节点、simplejson、soxr 重采样、BC1 块、Tree-sitter 语法、ujson 和 Yarl。`mypy` 带入 `mypy-extensions` 1.2.0。`tiktoken` 0.9.0 在编码时从 `openaipublic.blob.core.windows.net` 下载 `cl100k_base.tiktoken`。断网沙箱完不成这次下载，所以没有安装。`sourmash` 4.8.14 在 gVisor 里解释器退出时收到 SIGSEGV，所以没有安装。`xgboost` 2.1.4 要求 `nvidia-nccl-cu12`。镜像已经用 `xgboost-cpu` 提供 `xgboost` 模块，所以没有再安装这个发行包。ELF NEEDED 的检查脚本是 `screen_needed.py`。

构建后可在断网容器用 `smoke.py` 验证包导入、PDF 和图表生成，并检查常见数据类型行为。在安装了 `runsc` 的 worker 主机还可以运行 `TestCompatiblePythonImage`，将 `SYNTROFIC_TEX_TEST_PYTHON_COMPAT_IMAGE` 设为镜像 ID，并指定 `SYNTROFIC_TEX_TEST_DOCKER_SOCKET`。

```sh
docker run --rm -i --pull=never --runtime=runsc --network=none --read-only \
  --tmpfs /tmp:rw,noexec,nosuid,nodev,size=32m \
  -e MPLBACKEND=Agg -e MPLCONFIGDIR=/tmp -e OPENBLAS_NUM_THREADS=1 \
  --entrypoint python3 "$SYNTROFIC_TEX_PYTHON_IMAGE" -I -B - < smoke.py
```

更新包时用 uv 0.9.0 分别将 `--python-platform` 设为 `x86_64-manylinux_2_36` 和 `aarch64-manylinux_2_36`，确认两边解析结果相同，再更新共享锁文件。基础镜像是 Debian Bookworm，glibc 是 2.36。`bcrypt` 4.3.0 和 `cryptography` 46.0.3 的 wheel 要求 glibc 2.34。`robotraconteur` 1.2.7 的 wheel 要求 glibc 2.35。

```sh
uv pip compile --python-version 3.13.14 --python-platform x86_64-manylinux_2_36 \
  --index-url https://pypi.org/simple --only-binary=:all: --generate-hashes \
  --find-links lock-wheels \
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

候选文件须符合 CPython 3.13.14 的 `Requires-Python` 和 ABI，并为通用 wheel 或声明 glibc ≤ 2.36 的 `manylinux` wheel。每种架构依次按解释器和平台标签优先级、文件名选择证据。盘点范围是固定版本的单包制品，依赖解析、原生系统库、联网能力和 SDL 等浏览器行为需另行验证。上表仍把 `asciitree` 0.3.3、`atomicwrites` 1.4.1、`peewee` 3.17.9、`screed` 1.1.3 和 `vrplib` 2.0.1 计为缺少符合条件的 wheel，因为候选列只采纳 PyPI 发布物。前四个版本在 PyPI 只有源码包。`vrplib` 2.0.1 的 PyPI wheel 已撤回，SHA-256 也与锁文件不同。镜像安装 `lock-wheels/` 里的锁文件 wheel。 [PyPI JSON API](https://docs.pypi.org/api/json/) · [PyPA wheel 兼容性规范](https://packaging.python.org/en/latest/specifications/platform-compatibility-tags/)

在本目录用固定 npm 发行物中的锁文件重新生成盘点。首次运行读取 PyPI 元数据，后续加 `--offline` 可从缓存重现同一份结果。

```sh
uv run --with packaging==25.0 python audit.py /path/to/pyodide-lock.json \
  --cache /path/to/pypi-metadata > pyodide-packages.csv
```
