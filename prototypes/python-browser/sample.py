import asyncio
from pathlib import Path

from js import Uint8Array, fetch, self
from pyodide.ffi import create_proxy, to_js
from pyodide.http import pyfetch
import tomli
import xxhash

assert self.constructor.name == "DedicatedWorkerGlobalScope"
assert not hasattr(self, "document")
assert Uint8Array.new(to_js([3, 4]))[1] == 4
callback = create_proxy(lambda value: value + 1)
try:
    assert callback(41) == 42
finally:
    callback.destroy()

assert tomli.loads("key = 42")["key"] == 42
assert xxhash.xxh32(b"test").hexdigest() == "3e2023cf"
response = await pyfetch("/fixture.json")
assert (await response.json())["text"] == "asset from Go"
assert (await (await fetch("/fixture.json")).json()).text == "asset from Go"
try:
    await pyfetch("http://192.0.2.1/external")
except OSError:
    pass
else:
    raise AssertionError("external fetch unexpectedly reached the network")
assert await asyncio.sleep(0, result=7) == 7
Path("/result.txt").write_text("asset from Go\n")
print("worker-host: ok")
True
