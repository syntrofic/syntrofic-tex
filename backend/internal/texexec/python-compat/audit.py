"""Inventory native wheels at the versions in Ayakaleaf Pro's Pyodide lock."""

import argparse
from collections import Counter
from concurrent.futures import ThreadPoolExecutor
import csv
from hashlib import sha256
import json
from pathlib import Path
import sys
from time import sleep
from urllib.error import HTTPError, URLError
from urllib.request import urlopen

from packaging.specifiers import SpecifierSet
from packaging.tags import compatible_tags, cpython_tags
from packaging.utils import canonicalize_name, parse_wheel_filename


LOCK_SHA256 = "3256ffc76388de0e37f4b34d42ab484268d1afc675179ff97b2a5bb14f84ccac"
PYTHON = "3.13.14"
ARCHES = ("x86_64", "aarch64")
BROWSER_PACKAGES = {"micropip", "pyodide-http", "pyodide-unix-timezones"}


def wheel_tags(arch):
    # Debian Bookworm uses glibc 2.36. Require a declared glibc floor for
    # native wheels, rather than accepting generic linux_<arch> filenames.
    floor = 5 if arch == "x86_64" else 17
    platforms = [f"manylinux_2_{minor}_{arch}" for minor in range(36, floor - 1, -1)]
    platforms += [f"manylinux2014_{arch}"]
    if arch == "x86_64":
        platforms += ["manylinux2010_x86_64", "manylinux1_x86_64"]
    tags = list(cpython_tags((3, 13), abis=["cp313"], platforms=platforms))
    tags.extend(compatible_tags((3, 13), interpreter="cp313", platforms=platforms))
    return {tag: priority for priority, tag in enumerate(tags)}


def fetch_release(name, version):
    for attempt in range(4):
        try:
            with urlopen(f"https://pypi.org/pypi/{name}/{version}/json", timeout=25) as response:
                return json.load(response)
        except HTTPError as error:
            if error.code == 404:
                return None
            if attempt == 3 or (error.code != 429 and error.code < 500):
                raise
        except (TimeoutError, URLError):
            if attempt == 3:
                raise
        sleep(2 ** attempt)


def load_release(name, version, cache, offline):
    path = cache / f"{canonicalize_name(name)}-{version}.json"
    if path.is_file():
        return json.loads(path.read_bytes())
    if offline:
        raise FileNotFoundError(path)
    release = fetch_release(name, version)
    temporary = path.with_suffix(".tmp")
    temporary.write_text(json.dumps(release, sort_keys=True), encoding="utf-8")
    temporary.replace(path)
    return release


def available_wheels(name, release, priorities):
    wheels = {arch: [] for arch in ARCHES}
    for candidate in release["urls"]:
        filename = candidate["filename"]
        if candidate["yanked"] or candidate["packagetype"] != "bdist_wheel":
            continue
        requires_python = candidate["requires_python"] or release["info"]["requires_python"] or ""
        if not SpecifierSet(requires_python).contains(PYTHON):
            continue
        distribution, _, _, tags = parse_wheel_filename(filename)
        if distribution != canonicalize_name(name):
            continue
        for arch, compatible in priorities.items():
            ranks = [compatible[tag] for tag in tags if tag in compatible]
            if ranks:
                wheels[arch].append((min(ranks), filename, candidate["digests"]["sha256"]))
    return [min(wheels[arch], default=(0, "", ""))[1:] for arch in ARCHES]


def classify(entry, cache, offline, priorities):
    name, record = entry
    version, kind = record["version"], record["package_type"]
    prefix = (name, version, kind, ",".join(record.get("imports", [])), record["file_name"], record["sha256"])
    if name.endswith("-tests") or name in {"test", "cffi-example"}:
        return (*prefix, "test-or-example", "", "", "", "")
    if kind == "cpython_module":
        return (*prefix, "stdlib-component", "", "", "", "")
    if kind == "shared_library":
        return (*prefix, "wasm-runtime-library", "", "", "", "")
    if name in BROWSER_PACKAGES:
        return (*prefix, "pyodide-runtime", "", "", "", "")
    release = load_release(name, version, cache, offline)
    if release is None:
        return (*prefix, "no-pypi-release", "", "", "", "")
    amd64, arm64 = available_wheels(name, release, priorities)
    if amd64[0] and arm64[0]:
        universal = amd64[0].endswith("-none-any.whl") and arm64[0].endswith("-none-any.whl")
        status = "universal-wheel" if universal else "wheels-both"
    elif amd64[0]:
        status = "wheel-amd64"
    elif arm64[0]:
        status = "wheel-arm64"
    else:
        status = "no-compatible-wheel"
    return (*prefix, status, *amd64, *arm64)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("lock", type=Path)
    parser.add_argument("--cache", required=True, type=Path, help="Cache PyPI release metadata here.")
    parser.add_argument("--offline", action="store_true", help="Read only previously cached responses.")
    options = parser.parse_args()
    raw = options.lock.read_bytes()
    if sha256(raw).hexdigest() != LOCK_SHA256:
        parser.error("lock digest differs from the pinned pyodide npm 0.29.3 artifact")
    packages = json.loads(raw)["packages"]
    options.cache.mkdir(parents=True, exist_ok=True)
    priorities = {arch: wheel_tags(arch) for arch in ARCHES}
    columns = ("package", "version", "pyodide_type", "imports", "pyodide_artifact", "pyodide_sha256",
               "native_status", "amd64_wheel", "amd64_sha256", "arm64_wheel", "arm64_sha256")
    output = csv.writer(sys.stdout, lineterminator="\n")
    with ThreadPoolExecutor(max_workers=5) as pool:
        rows = list(pool.map(lambda p: classify(p, options.cache, options.offline, priorities), sorted(packages.items())))
    output.writerow(columns)
    output.writerows(rows)
    print(dict(sorted(Counter(row[6] for row in rows).items())), file=sys.stderr)


if __name__ == "__main__":
    main()
