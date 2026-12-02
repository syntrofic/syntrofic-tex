import { loadPyodide } from '/runtime/pyodide.mjs'

try {
  const indexURL = new URL('/runtime/', location.href).href
  const python = await loadPyodide({ indexURL, packageBaseUrl: indexURL })
  const stdout = []
  python.setStdout({ batched: line => stdout.push(line) })
  const code = await (await fetch('/sample.py')).text()
  await python.loadPackagesFromImports(code)
  const value = await python.runPythonAsync(code)
  postMessage({ value: String(value), stdout, output: python.FS.readFile('/result.txt', { encoding: 'utf8' }) })
} catch (error) {
  postMessage({ error: String(error) })
}
