"""Report ELF NEEDED sonames a dual-arch wheel does not ship and the base image lacks.

Reads pyodide-packages.csv. Downloads the recorded amd64 and arm64 wheels, then
prints one row per package. A soname is satisfied when the wheel ships it or
the allow-file lists that filename. The allow-file is the base image's shared
libraries, one filename per line.
"""

import argparse
from concurrent.futures import ThreadPoolExecutor, as_completed
import csv
from hashlib import sha256
import json
import struct
import sys
from time import sleep
import zipfile
from pathlib import Path
from urllib.error import HTTPError, URLError
from urllib.request import urlopen

# The loader is provided by the target glibc, not by a scanned image of one architecture.
LOADERS = {"ld-linux-x86-64.so.2", "ld-linux-aarch64.so.1", "linux-vdso.so.1"}


def elf_info(data):
    if len(data) < 64 or data[:4] != b"\x7fELF" or data[4] != 2 or data[5] != 1:
        return None
    e_phoff = struct.unpack_from("<Q", data, 32)[0]
    e_phentsize = struct.unpack_from("<H", data, 54)[0]
    e_phnum = struct.unpack_from("<H", data, 56)[0]
    loads = []
    dyn_off = dyn_sz = None
    for index in range(e_phnum):
        off = e_phoff + index * e_phentsize
        p_type, _, p_offset, p_vaddr, _, p_filesz, _, _ = struct.unpack_from("<IIQQQQQQ", data, off)
        if p_type == 1:
            loads.append((p_vaddr, p_offset, p_filesz))
        elif p_type == 2:
            dyn_off, dyn_sz = p_offset, p_filesz
    if dyn_off is None:
        return {"needed": [], "soname": None}

    def v2o(vaddr):
        for virt, offset, size in loads:
            if virt <= vaddr < virt + size:
                return offset + (vaddr - virt)
        raise ValueError(f"unmapped vaddr {vaddr:#x}")

    entries = []
    pos = dyn_off
    end = dyn_off + dyn_sz
    while pos + 16 <= end:
        tag, val = struct.unpack_from("<qQ", data, pos)
        pos += 16
        if tag == 0:
            break
        entries.append((tag, val))
    str_addr = next(val for tag, val in entries if tag == 5)
    str_off = v2o(str_addr)

    def getstr(offset):
        start = str_off + offset
        return data[start:data.index(b"\0", start)].decode()

    needed = []
    soname = None
    for tag, val in entries:
        if tag == 1:
            needed.append(getstr(val))
        elif tag == 14:
            soname = getstr(val)
    return {"needed": needed, "soname": soname}


def wheel_gap(path, allowed):
    provided = set()
    needed = set()
    with zipfile.ZipFile(path) as archive:
        for info in archive.infolist():
            if info.is_dir() or ".so" not in info.filename:
                continue
            provided.add(Path(info.filename).name)
            parsed = elf_info(archive.read(info))
            if not parsed:
                continue
            if parsed["soname"]:
                provided.add(parsed["soname"])
            needed.update(parsed["needed"])
    return sorted(soname for soname in needed if soname not in allowed and soname not in provided)


def locked_names(path):
    names = set()
    for line in path.read_text().splitlines():
        if "==" in line and not line.startswith(" "):
            names.add(line.split("==", 1)[0].lower().replace("_", "-"))
    return names


def read_url(url, timeout):
    last = None
    for attempt in range(4):
        try:
            with urlopen(url, timeout=timeout) as response:
                return response.read()
        except HTTPError as error:
            last = error
            if error.code not in (429, 500, 502, 503, 504) or attempt == 3:
                raise
        except (TimeoutError, URLError) as error:
            last = error
            if attempt == 3:
                raise
        sleep(2 ** attempt)
    raise last


def fetch_json(name, version):
    return json.loads(read_url(f"https://pypi.org/pypi/{name}/{version}/json", 60))


def materialize(cache, meta, filename, digest):
    dest = cache / filename
    if dest.is_file() and sha256(dest.read_bytes()).hexdigest() == digest:
        return dest
    match = next(item for item in meta["urls"] if item["filename"] == filename)
    blob = read_url(match["url"], 180)
    if sha256(blob).hexdigest() != digest:
        raise ValueError(f"digest mismatch for {filename}")
    dest.write_bytes(blob)
    return dest


def direct_requires(meta):
    requires = meta["info"].get("requires_dist") or []
    return [item.split(";")[0].strip() for item in requires if "extra ==" not in item]


def screen_row(row, cache, allowed):
    name, version = row["package"], row["version"]
    try:
        meta = fetch_json(name, version)
        gaps = {}
        for arch, filename, digest in (
            ("amd64", row["amd64_wheel"], row["amd64_sha256"]),
            ("arm64", row["arm64_wheel"], row["arm64_sha256"]),
        ):
            path = materialize(cache, meta, filename, digest)
            gaps[arch] = wheel_gap(path, allowed)
        missing = sorted(set(gaps["amd64"]) | set(gaps["arm64"]))
        return name, version, "EXTERNAL" if missing else "OK", missing, direct_requires(meta), gaps
    except Exception as error:
        return name, version, "ERROR", [str(error)], [], {}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--csv", required=True, type=Path)
    parser.add_argument("--lock", required=True, type=Path)
    parser.add_argument("--allow", required=True, type=Path)
    parser.add_argument("--cache", required=True, type=Path)
    parser.add_argument("--only", action="append", default=[], help="Screen this package name. Repeatable.")
    options = parser.parse_args()
    allowed = {line.strip() for line in options.allow.read_text().splitlines() if line.strip()} | LOADERS
    locked = locked_names(options.lock)
    wanted = {name.lower().replace("_", "-") for name in options.only}
    rows = []
    with options.csv.open() as handle:
        for row in csv.DictReader(handle):
            if row["native_status"] != "wheels-both":
                continue
            name = row["package"].lower().replace("_", "-")
            if name in locked or (wanted and name not in wanted):
                continue
            rows.append(row)
    options.cache.mkdir(parents=True, exist_ok=True)
    print("status\tpackage\tversion\tmissing\trequires", flush=True)
    failures = 0
    with ThreadPoolExecutor(max_workers=6) as pool:
        futures = [pool.submit(screen_row, row, options.cache, allowed) for row in rows]
        for future in as_completed(futures):
            name, version, status, missing, requires, gaps = future.result()
            if status == "ERROR":
                failures += 1
            detail = ",".join(missing) or "-"
            if gaps and gaps["amd64"] != gaps["arm64"]:
                detail += f" amd64={','.join(gaps['amd64']) or '-'} arm64={','.join(gaps['arm64']) or '-'}"
            print(f"{status}\t{name}\t{version}\t{detail}\t{';'.join(requires) or '-'}", flush=True)
    if failures:
        sys.exit(1)


if __name__ == "__main__":
    main()
