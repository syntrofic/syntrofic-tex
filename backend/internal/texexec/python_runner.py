import hashlib
from collections import deque
import io
import json
import os
from pathlib import Path
import selectors
import shutil
import stat
import subprocess
import sys
import tarfile
import tempfile


WORKSPACE = Path("/project")
IMPORTS = Path("/work/python-imports")
MAX_FILES = 50
MAX_FILE_BYTES = 50 * 1024 * 1024
MAX_TOTAL_BYTES = 100 * 1024 * 1024
MAX_LOG_BYTES = 1024 * 1024
MAX_LOG_LINES = 5000
MAX_LINE_BYTES = 16 * 1024
# Reserve room for the eventual visible tail, a displaced stderr diagnostic and
# the optional missing-package hint, within the original stream limits.
LIVE_LOG_BYTES = MAX_LOG_BYTES // 2
LIVE_LOG_LINES = MAX_LOG_LINES - 102
TAIL_LOG_BYTES = MAX_LOG_BYTES - LIVE_LOG_BYTES - (2 * (MAX_LINE_BYTES + 1))
TAIL_LOG_LINES = 100


SCRIPT = r"""
import ast
import asyncio
from decimal import Decimal
import inspect
import math
import os
from pathlib import Path
import sys
import traceback
import __future__

workspace = Path("/project")
script = workspace / sys.argv[1]
diagnostic_fd = int(sys.argv[2])
source = script.read_bytes()
sys.path[:0] = [str(script.parent), str(workspace)]
sys.argv = [str(script)]
logged = set()
destination = os.open("/work/python-imports", os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)

def record_read(event, args):
    if event != "open" or len(logged) >= 200:
        return
    value, _, flags = args
    if not isinstance(value, (str, bytes)) or flags & os.O_ACCMODE == os.O_WRONLY:
        return
    name = os.path.abspath(os.fsdecode(value))
    if name.startswith("/project/") and name not in logged:
        logged.add(name)
        os.write(destination, (name + "\n").encode("utf-8", errors="replace"))

sys.addaudithook(record_read)


def report_exception(error_type, error, frame):
    try:
        message = traceback.format_exception_only(error_type, error)[-1].strip()
        os.write(diagnostic_fd, message[:16384].encode("utf-8", errors="replace")[:16384])
    except OSError:
        pass
    finally:
        sys.__excepthook__(error_type, error, frame)


sys.excepthook = report_exception
module = ast.parse(source, filename=str(script))
expression = None
if module.body and isinstance(module.body[-1], ast.Expr):
    expression = ast.Expression(module.body.pop().value)

namespace = {"__name__": "__main__", "__file__": str(script), "__package__": None}
flags = ast.PyCF_ALLOW_TOP_LEVEL_AWAIT
compiled = compile(module, str(script), "exec", flags=flags, dont_inherit=True)
last = None
if expression is not None:
    for name in __future__.all_feature_names:
        flags |= compiled.co_flags & getattr(__future__, name).compiler_flag
    last = compile(expression, str(script), "eval", flags=flags, dont_inherit=True)

async def execute_async():
    pending = eval(compiled, namespace)
    if compiled.co_flags & inspect.CO_COROUTINE:
        await pending
    if last is not None:
        result = eval(last, namespace)
        return await result if last.co_flags & inspect.CO_COROUTINE else result

if (compiled.co_flags | (last.co_flags if last else 0)) & inspect.CO_COROUTINE:
    value = asyncio.run(execute_async())
else:
    exec(compiled, namespace)
    value = eval(last, namespace) if last else None
def format_last_value(value):
    if isinstance(value, bool):
        return "true" if value else "false"
    if isinstance(value, int):
        return str(int.__int__(value))
    if isinstance(value, str):
        return str.__str__(value)
    if isinstance(value, float):
        value = float.__float__(value)
        if math.isnan(value):
            return "NaN"
        if math.isinf(value):
            return "Infinity" if value > 0 else "-Infinity"
        if value == 0:
            return "0"
        digits = repr(value)
        if 1e-6 <= abs(value) < 1e21:
            return format(Decimal(digits), "f").removesuffix(".0")
        mantissa, exponent = digits.split("e")
        return f"{mantissa}e{int(exponent):+d}"
    return str(value)

if value is not None:
    print(format_last_value(value))
"""


def publish(stream, line):
    print(json.dumps({"stream": stream, "line": line}, ensure_ascii=False), file=sys.stderr, flush=True)


def run_script(script):
    with tempfile.TemporaryFile(dir="/work") as diagnostic:
        return run_with_diagnostic(script, diagnostic)


def run_with_diagnostic(script, diagnostic):
    child = subprocess.Popen(
        [sys.executable, "-I", "-u", "-B", "-c", SCRIPT, script, str(diagnostic.fileno())],
        cwd=WORKSPACE,
        env={**os.environ, "MPLBACKEND": "Agg", "MPLCONFIGDIR": "/work/matplotlib",
             "OPENBLAS_NUM_THREADS": "1"},
        stdin=subprocess.DEVNULL,
        stdout=subprocess.PIPE,
        stderr=subprocess.PIPE,
        pass_fds=(diagnostic.fileno(),),
    )
    sent_bytes = 0
    sent_lines = 0
    tail_bytes = 0
    tail = deque()
    last_stderr = None
    failure = "generic"
    partial = {"stdout": b"", "stderr": b""}

    def emit(stream, data):
        nonlocal sent_bytes, sent_lines, tail_bytes, last_stderr, failure
        line = data[:MAX_LINE_BYTES].decode("utf-8", errors="replace").rstrip("\r")
        # Invalid UTF-8 can expand to several bytes per character on decode.
        line = line.encode("utf-8")[:MAX_LINE_BYTES].decode("utf-8", errors="ignore")
        size = len(line.encode("utf-8")) + 1
        if stream == "stderr":
            if b"ModuleNotFoundError:" in data:
                failure = "ModuleNotFoundError"
            elif b"SyntaxError:" in data and failure == "generic":
                failure = "SyntaxError"
        if not tail and sent_bytes + size <= LIVE_LOG_BYTES and sent_lines < LIVE_LOG_LINES:
            sent_bytes += size
            sent_lines += 1
            publish(stream, line)
            if stream == "stderr" and line:
                last_stderr = None
            return
        entry = (stream, line, size)
        if stream == "stderr" and line:
            last_stderr = entry
        tail.append(entry)
        tail_bytes += size
        while len(tail) > TAIL_LOG_LINES or tail_bytes > TAIL_LOG_BYTES:
            tail_bytes -= tail.popleft()[2]

    with selectors.DefaultSelector() as selector:
        selector.register(child.stdout, selectors.EVENT_READ, "stdout")
        selector.register(child.stderr, selectors.EVENT_READ, "stderr")
        while selector.get_map():
            for key, _ in selector.select():
                stream = key.data
                data = os.read(key.fd, 8192)
                if not data:
                    if partial[stream]:
                        emit(stream, partial[stream])
                    selector.unregister(key.fileobj)
                    continue
                complete, *pieces = data.split(b"\n")
                if not pieces:
                    partial[stream] = (partial[stream] + complete)[:MAX_LINE_BYTES]
                    continue
                emit(stream, partial[stream] + complete)
                for line in pieces[:-1]:
                    emit(stream, line)
                partial[stream] = pieces[-1]
    status = child.wait()
    for stream, line, _ in tail:
        publish(stream, line)
    if status == 0:
        return None
    diagnostic.seek(0)
    exception = diagnostic.read(MAX_LINE_BYTES).decode("utf-8", errors="ignore")
    if tail and exception:
        if not any(stream == "stderr" and exception == line for stream, line, _ in tail):
            publish("stderr", exception)
    elif last_stderr is not None and not any(entry is last_stderr for entry in tail):
        publish(last_stderr[0], last_stderr[1])
    if failure == "ModuleNotFoundError":
        publish("stderr", "Only packages in this Python runtime are available. Runtime package installation is unavailable.")
    return failure


def included_files(root):
    for folder, directories, files in os.walk(root, followlinks=False):
        directories.sort()
        for name in sorted(files):
            candidate = Path(folder) / name
            metadata = candidate.lstat()
            if stat.S_ISREG(metadata.st_mode):
                yield candidate, metadata.st_size


def find_outputs(initial_mtime):
    outputs = []
    total = 0
    for candidate, size in included_files(WORKSPACE):
        relative = candidate.relative_to(WORKSPACE).as_posix()
        original = Path("/input") / relative
        # A script can intentionally write the same bytes. Use the staged
        # timestamp as well as the contents to recognize that output.
        if (original.is_file() and size == original.stat().st_size
                and candidate.stat().st_mtime_ns == initial_mtime.get(relative)):
            with candidate.open("rb") as current, original.open("rb") as previous:
                if hashlib.file_digest(current, "sha256").digest() == hashlib.file_digest(previous, "sha256").digest():
                    continue
        if size > MAX_FILE_BYTES:
            raise ValueError(f"Output limit exceeded: {relative} is {(size + 1048575) // 1048576}MB (max 50MB per file)")
        outputs.append((relative, candidate, size))
        total += size
        if len(outputs) > MAX_FILES:
            raise ValueError(f"Output limit exceeded: {len(outputs)} files generated (max 50)")
        if total > MAX_TOTAL_BYTES:
            raise ValueError(f"Output limit exceeded: {(total + 1048575) // 1048576}MB total (max 100MB)")
    return outputs


def imported_paths(outputs):
    written = {item[0] for item in outputs}
    if not IMPORTS.is_file() or IMPORTS.is_symlink():
        return []
    with IMPORTS.open("rb") as source:
        paths = source.read(256 * 1024).decode("utf-8", errors="replace").splitlines()
    prefix = str(WORKSPACE) + "/"
    return sorted({name[len(prefix):] for name in paths if name.startswith(prefix) and name[len(prefix):] not in written})


def write_result(failure, outputs):
    with tarfile.open(fileobj=sys.stdout.buffer, mode="w|", format=tarfile.PAX_FORMAT) as archive:
        metadata = json.dumps({
            "status": "failure" if failure else "success",
            "errorType": failure or "",
            "imports": imported_paths(outputs),
            "paths": [item[0] for item in outputs],
        }).encode("utf-8")
        result = tarfile.TarInfo("result.json")
        result.size = len(metadata)
        archive.addfile(result, io.BytesIO(metadata))
        for number, (_, candidate, size) in enumerate(outputs):
            descriptor = os.open(candidate, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
            with os.fdopen(descriptor, "rb") as file:
                observed = os.fstat(file.fileno())
                if not stat.S_ISREG(observed.st_mode) or observed.st_size != size:
                    raise RuntimeError("Generated file changed while collecting output")
                output = tarfile.TarInfo(f"outputs/{number}")
                output.size = size
                archive.addfile(output, file)


# The tmpfs root is writable by, but not owned by, the sandbox user.
# Copy its children without applying the read-only mount's metadata to it.
for entry in Path("/input").iterdir():
    target = WORKSPACE / entry.name
    if entry.is_dir():
        shutil.copytree(entry, target)
    else:
        shutil.copyfile(entry, target)
initial_mtime = {file.relative_to(WORKSPACE).as_posix(): file.stat().st_mtime_ns
                 for file, _ in included_files(WORKSPACE)}
error_type = run_script(sys.argv[1])
generated = []
if not error_type:
    try:
        generated = find_outputs(initial_mtime)
    except ValueError as error:
        publish("info", str(error))
        error_type = "OutputLimitExceeded"
write_result(error_type, generated)
