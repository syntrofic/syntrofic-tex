import path from 'path-browserify'
import { deleteJSON, postJSON } from '@/infrastructure/fetch-json'
import { debugConsole } from '@/utils/debugging'
import type { BatchUploadItem } from '@/infrastructure/batch-file-uploader'
import type { FileUploader } from './python-runner'
import type { LifecycleCallback, OutputCallback } from './pyodide-worker-client'
import type { ExecutionErrorType, OutputStream, ProjectFileData } from './pyodide-worker-messages'
import { uploadPythonOutputs } from './upload-python-outputs'

type FileReference = { number: number; path: string }

type Result = {
  type: 'result'
  status: 'success' | 'failure' | 'error' | 'terminated' | 'timedout'
  errorType?: ExecutionErrorType
  imports: string[]
  files: FileReference[]
}

type Event =
  | { type: 'line'; stream: OutputStream; line: string; sequence: number }
  | Result

type ActiveRun = { controller: AbortController; url?: string }

type Options = {
  projectId: string
  onOutput: OutputCallback
  onLifecycle: LifecycleCallback
  fileUploader: FileUploader
}

export class ServerPythonClient {
  private readonly url: string
  private active: ActiveRun | undefined
  private closed = false

  constructor(private readonly options: Options) {
    this.url = `/project/${encodeURIComponent(options.projectId)}/python`
    this.ready()
  }

  runCode(
    _code: string,
    {
      fileId,
      executionId,
    }: { fileId: string; executionId: string; files: ProjectFileData[] }
  ) {
    this.cancel()
    const run: ActiveRun = { controller: new AbortController() }
    this.active = run
    void this.execute(run, fileId, executionId)
  }

  reset() {
    this.cancel()
    this.ready()
  }

  destroy() {
    this.closed = true
    this.cancel()
  }

  private ready() {
    queueMicrotask(() => {
      if (!this.closed) this.options.onLifecycle({ type: 'loaded' })
    })
  }

  private cancel() {
    const run = this.active
    this.active = undefined
    if (run) {
      run.controller.abort()
      if (run.url) void deleteJSON(run.url).catch(debugConsole.error)
    }
  }

  private async execute(run: ActiveRun, fileId: string, executionId: string) {
    const signal = run.controller.signal
    const print = (stream: OutputStream, message: string) => {
      if (!signal.aborted) this.options.onOutput(stream, message, fileId, executionId)
    }
    const finish = (result: Result, failedUploads: string[] = []) => {
      if (this.active !== run) return
      this.active = undefined
      this.options.onLifecycle({
        type: 'run-finished',
        fileId,
        executionId,
        success: result.status === 'success' && failedUploads.length === 0,
        outputs: result.files.map(file => file.path),
        imports: result.imports,
        failedUploads,
        errorType: failedUploads.length ? 'UploadFileError' : result.errorType,
      })
    }
    try {
      // The server creates the run from already-confirmed project contents.
      const { id } = await postJSON<{ id: string }>(this.url, {
        body: { documentId: fileId },
      })
      run.url = `${this.url}/${encodeURIComponent(id)}`
      if (signal.aborted) {
        await deleteJSON(run.url)
        return
      }

      let after = 0
      let result: Result | undefined
      const onLine = (event: Extract<Event, { type: 'line' }>) => {
        if (event.sequence > after) {
          print(event.stream, event.line)
          after = event.sequence
        }
      }
      for (let attempt = 0; !result && attempt < 3; attempt++) {
        try {
          result = await readRun(
            `${run.url}/events?after=${after}`,
            signal,
            onLine
          )
        } catch (error) {
          if (signal.aborted || attempt === 2) throw error
        }
      }
      if (!result) throw new Error('Python output stream ended before completion')
      if (result.status === 'timedout') print('info', 'Execution timed out')
      if (result.status === 'terminated') print('info', 'Execution interrupted')
      if (result.status === 'error') print('stderr', 'Python runtime was unavailable')
      if (result.status !== 'success') {
        finish(result)
        return
      }

      const items: BatchUploadItem[] = []
      const failed: string[] = []
      for (const output of result.files) {
        try {
          const response = await fetch(`${run.url}/files/${output.number}`, {
            signal,
          })
          if (!response.ok) throw new Error(`HTTP ${response.status}`)
          items.push({
            file: await response.blob(),
            name: path.basename(output.path),
            relativePath: output.path,
          })
        } catch (error) {
          if (signal.aborted) return
          failed.push(output.path)
          print('stderr', `Failed to download generated file ${output.path}: ${error}`)
        }
      }
      if (signal.aborted) return
      const failedUploads = await uploadPythonOutputs(
        items,
        this.options.fileUploader,
        message => print('stderr', message)
      )
      finish(result, [...failed, ...failedUploads])
    } catch (error) {
      if (signal.aborted) return
      print('stderr', error instanceof Error ? error.message : String(error))
      finish({
        type: 'result',
        status: 'error',
        files: [],
        imports: [],
        errorType: 'generic',
      })
    }
  }
}

async function readRun(
  url: string,
  signal: AbortSignal,
  line: (event: Extract<Event, { type: 'line' }>) => void
): Promise<Result | undefined> {
  const response = await fetch(url, { signal })
  if (!response.ok || !response.body) {
    throw new Error(`Cannot read Python output (HTTP ${response.status})`)
  }
  const reader = response.body.getReader()
  const decoder = new TextDecoder()
  let pending = ''
  try {
    while (true) {
      const next = await reader.read()
      pending += decoder.decode(next.value, { stream: !next.done })
      const events = pending.split('\n')
      pending = events.pop() ?? ''
      for (const raw of events) {
        const event: Event = JSON.parse(raw)
        if (event.type === 'result') return event
        line(event)
      }
      if (next.done) return
    }
  } finally {
    await reader.cancel().catch(() => {})
  }
}
