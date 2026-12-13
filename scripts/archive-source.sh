#!/usr/bin/env bash
# Pack the corresponding source for the syntrofic-tex revision being built.
# usage: archive-source.sh <output.tar.gz> [revision]
# When revision is omitted, the script uses the worktree revision.
# A provided revision must match that worktree revision.
set -euo pipefail

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd -- "$here/.." && pwd)
# shellcheck source=revision.sh
source "$here/revision.sh"

if [[ $# -gt 2 ]]; then
  printf 'usage: archive-source.sh <output.tar.gz> [revision]\n' >&2
  exit 1
fi

out=${1:-${SYNTROFIC_TEX_SOURCE_ARCHIVE_OUT:-$repo/dist/source.tar.gz}}
case "$out" in
  /*) ;;
  *) out=$repo/$out ;;
esac
if [[ "$out" == "/" || "$out" == "$repo" || "$out" == "$repo/backend" ]]; then
  printf 'refusing archive path %s\n' "$out" >&2
  exit 1
fi

syntrofic_tex_release_identity "$repo"
if [[ $# -ge 2 && "$2" != "$syntrofic_tex_revision" ]]; then
  printf 'revision %s does not match the worktree revision %s\n' "$2" "$syntrofic_tex_revision" >&2
  exit 1
fi
revision=$syntrofic_tex_revision
if [[ ! "$revision" =~ ^[0-9a-f]{40}(-dirty)?$ ]]; then
  printf 'revision is not a git revision: %s\n' "$revision" >&2
  exit 1
fi

parent=$(dirname -- "$out")
mkdir -p -- "$parent"
tmp=$(mktemp "$parent/.source.tar.gz.XXXXXX")
cleanup() {
  if [[ -n ${tmp:-} ]]; then
    rm -f -- "$tmp"
  fi
}
trap cleanup EXIT

python3 - "$repo" "$tmp" "$revision" <<'PY'
import gzip
import io
import os
import subprocess
import sys
import tarfile

repo, output, revision = sys.argv[1:4]
# Keep this sentence equal to sourceoffer.AttributionSentence.
attribution = (
    "Syntrofic TeX is a modified version of Ayakaleaf Pro pro-v6.3.4 and is licensed under AGPL-3.0.\n"
    "This program is free software under the GNU Affero General Public License, version 3.\n"
    "The running revision is " + revision + ".\n"
    "Upstream: https://github.com/ayaka-notes/ayakaleaf-pro/tree/pro-v6.3.4\n"
)
specs = [
    "package.json",
    "yarn.lock",
    ".yarnrc.yml",
    ".pnp.register.mjs",
    "tsconfig.backend.json",
    ".yarn",
    "libraries",
    "services",
    "tools",
    "server-ce/config/settings.js",
    "backend",
    "deploy",
    "scripts",
    "LICENSE",
]
listed = subprocess.run(
    ["git", "-C", repo, "ls-files", "-z", "--", *specs],
    check=True,
    stdout=subprocess.PIPE,
)
tracked = [item.decode() for item in listed.stdout.split(b"\0") if item]

blocked_parts = {"node_modules", "dist", ".git"}
blocked_names = {"saml-key.pem", "id_rsa", "id_dsa", "id_ed25519", "id_ecdsa", "credentials.json"}
max_extra = 2 * 1024 * 1024
output_abs = os.path.abspath(output)


def rejected(rel):
    parts = rel.split("/")
    base = parts[-1]
    lower = base.lower()
    if any(part in blocked_parts for part in parts):
        return True
    if base == ".env" or base.startswith(".env."):
        return True
    if lower.endswith((".key", ".p12", ".pfx")):
        return True
    if lower in blocked_names:
        return True
    return False


def junk(base):
    return base == ".DS_Store" or base.endswith("~") or base.endswith(".swp")


def regular_file(rel):
    full = os.path.join(repo, rel)
    if os.path.abspath(full) == output_abs:
        return None
    if os.path.islink(full):
        raise SystemExit("refusing symlink: " + rel)
    if not os.path.isfile(full):
        raise SystemExit("refusing non-regular source file: " + rel)
    return full


files = []
seen = set()
for rel in tracked:
    if rejected(rel):
        print("omitted " + rel, file=sys.stderr)
        continue
    if regular_file(rel) is None:
        continue
    seen.add(rel)
    files.append(rel)

for root_rel in ("backend", "scripts", "deploy"):
    root = os.path.join(repo, root_rel)
    if not os.path.isdir(root):
        continue
    for dirpath, dirnames, filenames in os.walk(root):
        dirnames[:] = sorted(name for name in dirnames if name not in blocked_parts)
        for name in filenames:
            if junk(name):
                continue
            full = os.path.join(dirpath, name)
            rel = os.path.relpath(full, repo).replace(os.sep, "/")
            if rel in seen or rejected(rel) or os.path.abspath(full) == output_abs:
                continue
            if os.path.islink(full) or not os.path.isfile(full):
                raise SystemExit("refusing non-regular untracked file: " + rel)
            if os.path.getsize(full) > max_extra:
                raise SystemExit("untracked source file exceeds 2 MiB: " + rel)
            seen.add(rel)
            files.append(rel)

files.sort()
required = {
    "LICENSE",
    "backend/go.mod",
    "backend/cmd/syntrofic-tex/main.go",
    "backend/internal/buildinfo/buildinfo.go",
    "backend/frontend/build.sh",
    "services/web/package.json",
    "package.json",
    "scripts/build-release.sh",
    "scripts/archive-source.sh",
}
missing = sorted(required - set(files))
if missing:
    raise SystemExit("corresponding source is missing: " + ", ".join(missing))


def add_bytes(archive, name, data):
    info = tarfile.TarInfo(name)
    info.size = len(data)
    info.mtime = 0
    info.mode = 0o644
    info.uid = 0
    info.gid = 0
    info.uname = ""
    info.gname = ""
    info.type = tarfile.REGTYPE
    archive.addfile(info, io.BytesIO(data))


with open(output, "wb") as raw:
    with gzip.GzipFile(filename="", mode="wb", fileobj=raw, mtime=0, compresslevel=9) as gz:
        with tarfile.open(fileobj=gz, mode="w", format=tarfile.GNU_FORMAT) as archive:
            add_bytes(archive, "REVISION", (revision + "\n").encode())
            add_bytes(archive, "ATTRIBUTION", attribution.encode())
            for rel in files:
                full = os.path.join(repo, rel)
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

found = set()
with open(output, "rb") as raw:
    with gzip.GzipFile(fileobj=raw, mode="rb") as gz:
        with tarfile.open(fileobj=gz, mode="r") as archive:
            for member in archive:
                name = member.name
                if name.startswith("/") or ".." in name.split("/"):
                    raise SystemExit("archive member path is unsafe: " + name)
                if rejected(name):
                    raise SystemExit("archive contains a rejected member: " + name)
                if member.issym() or member.islnk():
                    raise SystemExit("archive member is a link: " + name)
                found.add(name)
                if name == "REVISION":
                    body = archive.extractfile(member).read().decode()
                    if body != revision + "\n":
                        raise SystemExit("REVISION marker does not match " + revision)
                if name == "ATTRIBUTION":
                    text = archive.extractfile(member).read().decode()
                    if not text.startswith(attribution):
                        raise SystemExit("ATTRIBUTION marker does not match the license notice")

needed = required | {"REVISION", "ATTRIBUTION"}
absent = sorted(needed - found)
if absent:
    raise SystemExit("written archive is missing: " + ", ".join(absent))
print("members " + str(len(found)))
PY

mv -f -- "$tmp" "$out"
tmp=
trap - EXIT
printf 'source archive: %s\n' "$out"
printf 'revision %s\n' "$revision"
