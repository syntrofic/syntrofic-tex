#!/usr/bin/env bash
# Build a checksummed syntrofic-tex release directory.
# serve, migrate, and worker are subcommands of the one binary.
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd -- "$here/.." && pwd)
dest=${SYNTROFIC_TEX_RELEASE_DIR:-$repo/dist/release}
case "$dest" in
  /*) ;;
  *) dest=$repo/$dest ;;
esac
if [[ "$dest" == "/" || "$dest" == "$repo" || "$dest" == "$repo/backend" ]]; then
  printf 'refusing release directory %s\n' "$dest" >&2
  exit 1
fi

for tool in git go node python3; do
  if ! command -v "$tool" >/dev/null 2>&1; then
    printf 'required tool is not on PATH: %s\n' "$tool" >&2
    exit 1
  fi
done

cd -- "$repo"
# shellcheck source=revision.sh
source "$here/revision.sh"
syntrofic_tex_release_identity "$repo"
head=$syntrofic_tex_head
dirty=$syntrofic_tex_dirty
revision=$syntrofic_tex_revision

host_os=$(go env GOHOSTOS)
host_arch=$(go env GOHOSTARCH)
target_os=${GOOS:-$(go env GOOS)}
target_arch=${GOARCH:-$(go env GOARCH)}
go_version=$(go env GOVERSION)
node_version=$(node --version)
if [[ -z "$go_version" || -z "$node_version" ]]; then
  printf 'could not read the Go or Node version\n' >&2
  exit 1
fi

image_json=$(python3 - "$repo" <<'PY'
import json, re, sys

repo = sys.argv[1]
specs = [
    ("texlive", "backend/internal/texprofiles/catalog.go", "DefaultImage"),
    ("pandoc", "backend/internal/texexec/pandoc.go", "PandocImage"),
    ("python", "backend/internal/texexec/python.go", "PythonImage"),
]
images = []
for name, rel, identifier in specs:
    text = open(repo + "/" + rel, encoding="utf-8").read()
    matches = re.findall(rf'^\s*(?:const\s+)?{identifier}\s*=\s*"([^"]+)"', text, re.M)
    if len(matches) != 1 or re.fullmatch(r".+@sha256:[0-9a-f]{64}", matches[0]) is None:
        raise SystemExit(f"{rel}: {identifier} is not one pinned image reference")
    images.append({"name": name, "reference": matches[0]})
print(json.dumps(images, separators=(",", ":")))
PY
)

stage=$(mktemp -d "${TMPDIR:-/tmp}/syntrofic-tex-release.XXXXXX")
cleanup() {
  if [[ -n ${stage:-} ]]; then
    rm -rf -- "$stage"
  fi
}
trap cleanup EXIT

unset GOFLAGS
export CGO_ENABLED=0
export GOTOOLCHAIN=local
export SOURCE_DATE_EPOCH=0
export TZ=UTC

(
  cd -- "$repo/backend"
  GOOS="$target_os" GOARCH="$target_arch" go build \
    -trimpath \
    -buildvcs=false \
    -ldflags "-s -w -X github.com/syntrofic/syntrofic-tex/backend/internal/buildinfo.Revision=${revision}" \
    -o "$stage/syntrofic-tex" \
    ./cmd/syntrofic-tex
)

if [[ "$target_os" == "$host_os" && "$target_arch" == "$host_arch" ]]; then
  stamped=$("$stage/syntrofic-tex" version)
  if [[ "$stamped" != "$revision" ]]; then
    printf 'syntrofic-tex version printed %s, want %s\n' "$stamped" "$revision" >&2
    exit 1
  fi
fi

export SYNTROFIC_TEX_FRONTEND_SCRATCH=/tmp/syntrofic-tex-frontend-release
export SYNTROFIC_TEX_FRONTEND_BUILD_DIR="$stage/frontend"
"$repo/backend/frontend/build.sh"

python3 - "$stage/frontend" "$stage/frontend.tar.gz" <<'PY'
import gzip, os, sys, tarfile

source, output = sys.argv[1], sys.argv[2]
files = []
for dirpath, dirnames, filenames in os.walk(source):
    dirnames.sort()
    for name in filenames:
        full = os.path.join(dirpath, name)
        if os.path.islink(full) or not os.path.isfile(full):
            raise SystemExit("release archive only packs regular files: " + full)
        rel = os.path.relpath(full, source).replace(os.sep, "/")
        files.append((rel, full))
if not files:
    raise SystemExit("frontend build produced no files")
files.sort()
# An empty gzip name keeps the random stage path out of the header.
with open(output, "wb") as raw:
    with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0, compresslevel=9) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.GNU_FORMAT) as archive:
            for rel, full in files:
                info = tarfile.TarInfo(rel)
                info.size = os.path.getsize(full)
                info.mtime = 0
                info.mode = 0o644
                info.uid = 0
                info.gid = 0
                info.uname = ""
                info.gname = ""
                info.type = tarfile.REGTYPE
                with open(full, "rb") as handle:
                    archive.addfile(info, handle)
PY
rm -rf -- "$stage/frontend"
"$here/archive-source.sh" "$stage/source.tar.gz" "$revision"

python3 - "$stage" "$image_json" "$head" "$dirty" "$revision" "$go_version" "$node_version" "$target_os" "$target_arch" <<'PY'
import hashlib, json, pathlib, sys

stage = pathlib.Path(sys.argv[1])
images = json.loads(sys.argv[2])
artifacts = []
for name, filename in (("syntrofic-tex", "syntrofic-tex"), ("frontend", "frontend.tar.gz"), ("source", "source.tar.gz")):
    path = stage / filename
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    artifacts.append({"name": name, "path": filename, "sha256": digest.hexdigest()})
manifest = {
    "product": "syntrofic-tex",
    "git_head": sys.argv[3],
    "git_dirty": sys.argv[4] == "true",
    "revision": sys.argv[5],
    "go_version": sys.argv[6],
    "node_version": sys.argv[7],
    "goos": sys.argv[8],
    "goarch": sys.argv[9],
    "artifacts": artifacts,
    "images": images,
}
text = json.dumps(manifest, indent=2, sort_keys=True) + "\n"
(stage / "manifest.json").write_text(text, encoding="utf-8")
for item in artifacts:
    print(f"{item['sha256']}  {item['path']}")
print("revision " + manifest["revision"])
PY

mkdir -p -- "$(dirname -- "$dest")"
rm -rf -- "$dest"
mv -- "$stage" "$dest"
stage=
trap - EXIT
printf 'release directory: %s\n' "$dest"
