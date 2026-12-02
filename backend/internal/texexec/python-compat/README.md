# Python 兼容镜像

镜像预装 Ayakaleaf Pro `pro-v6.3.4` 中常用的 Pyodide 科学计算包的原生 Linux 对应版本。NumPy、SciPy、pandas 和其余直接依赖见 `requirements.in`。Matplotlib 采用提供 Python 3.13 Linux wheel 的 3.9.2。OpenCV 和 XGBoost 使用无界面和仅 CPU 的发行包，导入名称分别为 `cv2` 和 `xgboost`。

在本地 Linux 构建与 worker 架构一致的镜像，使用 Docker 返回的不可变镜像 ID。`linux/amd64` 和 `linux/arm64` 共用已锁定的 wheel 版本和 SHA-256。

```sh
# 从本目录执行，按 worker 架构调整 --platform。
docker build --platform linux/arm64 -t syntrofic-python-compat:3.13 .
export SYNTROFIC_TEX_PYTHON_IMAGE="$(docker image inspect --format '{{.Id}}' syntrofic-python-compat:3.13)"
```

构建阶段从 PyPI 获取锁定的 wheel。运行时继续使用 Go、River 和断网 gVisor 沙箱。浏览器环境专有的 `js`、`pyodide.ffi` 和 `pyodide.http` 不包含在原生镜像中。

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
