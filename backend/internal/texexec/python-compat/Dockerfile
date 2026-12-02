ARG PYTHON_BASE=docker.io/library/python:3.13.14-slim-bookworm@sha256:67a1e1f215ccda113cfc024e8639049257e88f273898f595b61476d128d387e8

FROM --platform=$BUILDPLATFORM $PYTHON_BASE AS wheelhouse
ARG TARGETARCH
COPY requirements.txt /requirements.txt
COPY lock-wheels/ /lock-wheels/
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) arch=x86_64; oldest=5; set -- --platform manylinux2010_x86_64 --platform manylinux1_x86_64 ;; \
      arm64) arch=aarch64; oldest=17; set -- ;; \
      *) echo "Unsupported Python image architecture: $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    set -- --platform "manylinux2014_${arch}" "$@"; \
    for minor in $(seq "$oldest" 36); do set -- --platform "manylinux_2_${minor}_${arch}" "$@"; done; \
    python3 -m pip download --disable-pip-version-check --no-cache-dir --dest /wheels \
      "$@" --python-version 3.13.14 --implementation cp --abi cp313 --no-deps \
      --index-url https://pypi.org/simple --only-binary=:all: \
      --find-links /lock-wheels \
      --require-hashes --requirement /requirements.txt

FROM $PYTHON_BASE
RUN --network=none \
    --mount=type=bind,from=wheelhouse,source=/wheels,target=/wheels \
    --mount=type=bind,from=wheelhouse,source=/requirements.txt,target=/tmp/requirements.txt \
    python3 -m pip install --disable-pip-version-check --no-cache-dir --no-compile \
      --no-index --find-links /wheels --only-binary=:all: \
      --require-hashes --requirement /tmp/requirements.txt \
 && python3 -m pip check
USER 65532:65532
