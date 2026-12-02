FROM docker.io/library/python:3.13.14-slim-bookworm@sha256:67a1e1f215ccda113cfc024e8639049257e88f273898f595b61476d128d387e8
COPY requirements.txt /tmp/python-requirements.txt
RUN python3 -m pip install --disable-pip-version-check --no-cache-dir --no-compile \
      --index-url https://pypi.org/simple --only-binary=:all: \
      --require-hashes --requirement /tmp/python-requirements.txt \
 && python3 -m pip check \
 && rm /tmp/python-requirements.txt
USER 65532:65532
