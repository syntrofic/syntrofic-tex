#!/usr/bin/env bash
# Check release artifact sha256 values against manifest.json.
set -euo pipefail

if [[ $# -gt 1 ]]; then
  printf 'usage: verify-release.sh [release-directory]\n' >&2
  exit 1
fi

here=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
repo=$(cd -- "$here/.." && pwd)
root=${1:-${SYNTROFIC_TEX_RELEASE_DIR:-$repo/dist/release}}
case "$root" in
  /*) ;;
  *) root=$repo/$root ;;
esac

if ! command -v python3 >/dev/null 2>&1; then
  printf 'required tool is not on PATH: python3\n' >&2
  exit 1
fi
if [[ ! -f "$root/manifest.json" ]]; then
  printf 'manifest.json is missing: %s\n' "$root/manifest.json" >&2
  exit 1
fi

python3 - "$root" <<'PY'
import hashlib, json, sys
from pathlib import Path

root = Path(sys.argv[1]).resolve()
try:
    manifest = json.loads((root / "manifest.json").read_text(encoding="utf-8"))
except json.JSONDecodeError:
    raise SystemExit("manifest.json is not valid JSON")

artifacts = manifest.get("artifacts") if isinstance(manifest, dict) else None
if not isinstance(artifacts, list) or not artifacts:
    raise SystemExit("manifest.json has no artifacts")

failed = False
for item in artifacts:
    if not isinstance(item, dict):
        print("manifest artifact is not an object", file=sys.stderr)
        failed = True
        continue
    name, expect = item.get("path"), item.get("sha256")
    if not isinstance(name, str) or name == "" or not isinstance(expect, str):
        print("manifest artifact is missing path or sha256", file=sys.stderr)
        failed = True
        continue
    path = (root / name).resolve()
    if path != root and root not in path.parents:
        print(f"artifact path escapes the release directory: {name}", file=sys.stderr)
        failed = True
        continue
    if not path.is_file():
        print(f"missing artifact: {name}", file=sys.stderr)
        failed = True
        continue
    digest = hashlib.sha256()
    with path.open("rb") as handle:
        for chunk in iter(lambda: handle.read(1024 * 1024), b""):
            digest.update(chunk)
    got = digest.hexdigest()
    if got != expect:
        print(f"{name} checksum mismatch", file=sys.stderr)
        failed = True
        continue
    print(f"{got}  {name}")

if failed:
    raise SystemExit(1)
print("checksums match")
PY
