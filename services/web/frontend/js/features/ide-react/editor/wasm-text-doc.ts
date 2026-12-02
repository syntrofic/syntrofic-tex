import { EventEmitter } from 'events'
import customSessionStorage from '@/infrastructure/session-storage'
import getMeta from '@/utils/meta'
import type { Socket } from '@/features/ide-react/connection/types/socket'
import type { EditOperation } from '../../../../../types/change'
import type {
  ShareJsConnectionState,
  ShareJsOperation,
} from './types/document'

type WasmDocument = {
  text(): string
  edit(operations: ShareJsOperation): { update: string } | string
  merge(update: string): EditOperation[] | string
  makeAnchor(from: number, to: number): CommentAnchor | string
  resolveAnchor(start: string, end: string): { position: number; text: string } | null
  close(): void
}

export type CommentAnchor = { start: string; end: string }

type WasmRuntime = Window & {
  Go: new () => {
    importObject: WebAssembly.Imports
    run(instance: WebAssembly.Instance): Promise<void>
  }
  newSyntroficTextDocument(state: string): WasmDocument | string
  mergeSyntroficTextUpdates(updates: string[]): { update: string } | string
}

type SavedUpdate = { update: string; undo: boolean; track: boolean }
type QueuedUpdate = SavedUpdate & { ops: EditOperation[] }

export const wasmBackupPrefix = 'doc.wasm-offline.'
const assets = '/static/syntrofic-tex/'
const runtime = globalThis as unknown as WasmRuntime
let loadedWasm: Promise<void> | undefined

export function loadWasmCollaboration() {
  if (!loadedWasm) {
    loadedWasm = (async () => {
      await new Promise<void>((resolve, reject) => {
        const script = document.createElement('script')
        script.src = assets + 'wasm_exec.js'
        script.onload = () => resolve()
        script.onerror = () => reject(new Error('Unable to load collaboration'))
        document.head.appendChild(script)
      })
      const go = new runtime.Go()
      const response = await fetch(assets + 'editor.wasm')
      if (!response.ok) {
        throw new Error('Unable to load collaboration')
      }
      const { instance } = await WebAssembly.instantiateStreaming(
        response,
        go.importObject
      )
      void go.run(instance)
    })().catch(error => {
      loadedWasm = undefined
      throw error
    })
  }
  return loadedWasm
}

// Adapt the Go text replica to the editor's existing document lifecycle,
// decorations, saving status and compile actions.
export class WasmTextDoc extends EventEmitter {
  readonly otType = 'sharejs-text-ot'
  readonly inflightSubmittedIds: string[] = []
  detach_cm6?: () => void
  lastServerActivity = performance.now()
  private readonly local: WasmDocument
  private readonly backupKey: string
  private queue: QueuedUpdate[] = []
  private inflight = 0
  private sendToken = 0
  private flushDelay = 2000
  private state: ShareJsConnectionState = 'ok'
  private trackChanges = false
  private timer?: number
  private closedText?: string

  constructor(
    private readonly id: string,
    private readonly socket: Socket,
    initialState: string,
    public version: number
  ) {
    super()
    const local = runtime.newSyntroficTextDocument(initialState)
    if (typeof local === 'string') {
      throw new Error(local)
    }
    this.local = local
    this.backupKey = wasmBackupPrefix + [
      getMeta('ol-user_id'),
      getMeta('ol-project_id'),
      id,
    ].join('.')
    const backup = customSessionStorage.getItem(this.backupKey)
    for (const item of Array.isArray(backup) ? backup : []) {
      const source = typeof item === 'string' ? { update: item } : item
      if (typeof source?.update !== 'string') {
        continue
      }
      const ops = this.local.merge(source.update)
      if (typeof ops === 'string') {
        continue
      }
      this.queue.push({ update: source.update, ops, undo: source.undo === true, track: source.track === true })
    }
    this.socket.on('wasmUpdateApplied', this.onRemoteUpdate)
    this.schedule()
  }

  get snapshot() {
    return this.getText()
  }

  get inflightOp() {
    return this.inflight > 0
      ? this.queue.slice(0, this.inflight).flatMap(item => item.ops)
      : null
  }

  get pendingOp() {
    return this.inflight < this.queue.length
      ? this.queue.slice(this.inflight).flatMap(item => item.ops)
      : null
  }

  getText() {
    return this.closedText ?? this.local.text()
  }

  async createCommentAnchor(from: number, to: number) {
    const result = this.local.makeAnchor(from, to)
    if (typeof result === 'string') {
      throw new Error(result)
    }
    await this.waitForSaved()
    return result
  }

  async waitForSaved() {
    if (this.queue.length !== 0) {
      await new Promise<void>((resolve, reject) => {
        const timeout = window.setTimeout(() => {
          this.removeListener('saved', onSaved)
          reject(new Error('Unable to save the current document'))
        }, 10000)
        const onSaved = () => {
          window.clearTimeout(timeout)
          resolve()
        }
        this.once('saved', onSaved)
        this.flush()
      })
    }
  }

  resolveCommentAnchor(anchor: CommentAnchor) {
    return this.local.resolveAnchor(anchor.start, anchor.end)
  }

  setReviewTracking(enabled: boolean) {
    this.trackChanges = enabled
  }

  insert(position: number, text: string, undo = false) {
    this.submitOp([{ p: position, i: text }], undo)
  }

  del(position: number, length: number, undo = false) {
    this.submitOp([
      { p: position, d: this.getText().slice(position, position + length) },
    ], undo)
  }

  submitOp(operations: ShareJsOperation, undo = false) {
    if (this.closedText !== undefined) {
      return
    }
    const result = this.local.edit(operations)
    if (typeof result === 'string') {
      window.setTimeout(() => this.emit('error', new Error(result)), 0)
      return
    }
    if (!result.update) {
      return
    }
    const ops = operations as EditOperation[]
    this.queue.push({ update: result.update, ops, undo, track: this.trackChanges })
    this.saveBackup()
    this.emit('submitted', ops)
    this.emit('change', ops, undefined, undefined, false)
    this.schedule()
  }

  mergeState(state: string, version: number, author?: string) {
    const ops = this.local.merge(state)
    if (typeof ops === 'string') {
      this.emit('error', new Error(ops))
      return
    }
    this.version = Math.max(this.version, version)
    this.lastServerActivity = performance.now()
    if (ops.length > 0) {
      for (const op of ops) {
        if ('i' in op) {
          this.emit('insert', op.p, op.i)
        } else {
          this.emit('delete', op.p, op.d)
        }
      }
      const message = { meta: { user_id: author } }
      this.emit('remoteop', ops, undefined, message)
      this.emit('change', ops, undefined, message, true)
    }
  }

  private onRemoteUpdate = (
    id: string,
    version: number,
    state: string,
    author: string
  ) => {
    if (id === this.id) {
      this.mergeState(state, version, author)
    }
  }

  setFlushDelay(delay: number) {
    this.flushDelay = delay
  }

  _connectionStateChanged(state: ShareJsConnectionState) {
    this.state = state
    this.inflight = 0
    this.sendToken++
    this.cancelTimer()
    this.schedule()
  }

  flush() {
    this.emit('flush', this.inflightOp, this.pendingOp, this.version)
    if (this.state !== 'ok' || this.inflight || this.queue.length === 0) {
      return
    }
    this.cancelTimer()
    const batch: string[] = []
    const { undo, track } = this.queue[0]
    let size = 0
    for (const item of this.queue) {
      if (
        batch.length &&
        (item.undo !== undo || item.track !== track ||
          size + item.update.length > 2 * 1024 * 1024)
      ) {
        break
      }
      batch.push(item.update)
      size += item.update.length
    }
    const result = runtime.mergeSyntroficTextUpdates(batch)
    if (typeof result === 'string') {
      this.emit('error', new Error(result))
      return
    }
    this.inflight = batch.length
    const token = ++this.sendToken
    this.emit('flipped_pending_to_inflight')
    this.timer = window.setTimeout(() => {
      this.timer = undefined
      this.inflight = 0
      this.flush()
    }, 5000)
    this.socket.emit('applyWasmUpdate', this.id, result.update, { undo, track }, (error, version) => {
      if (token !== this.sendToken) {
        return
      }
      this.cancelTimer()
      if (error) {
        this.emit('error', error)
        return
      }
      const acknowledged = this.queue.splice(0, this.inflight).flatMap(item => item.ops)
      this.inflight = 0
      this.version = Math.max(this.version, version)
      this.lastServerActivity = performance.now()
      this.saveBackup()
      this.emit('acknowledge', acknowledged)
      this.emit('operationAcknowledged', acknowledged)
      if (this.queue.length === 0) {
        this.emit('saved')
      }
      this.schedule()
    })
  }

  abandon() {
    this.queue = []
    this.inflight = 0
    this.sendToken++
    this.cancelTimer()
  }

  close() {
    if (this.closedText !== undefined) {
      return
    }
    this.closedText = this.local.text()
    this.abandon()
    this.socket.removeListener('wasmUpdateApplied', this.onRemoteUpdate)
    this.local.close()
  }

  private cancelTimer() {
    window.clearTimeout(this.timer)
    this.timer = undefined
  }

  private schedule() {
    if (
      this.state === 'ok' && !this.inflight &&
      this.queue.length > 0 && this.timer === undefined
    ) {
      this.timer = window.setTimeout(() => {
        this.timer = undefined
        this.flush()
      }, this.queue[0].track ? Math.min(this.flushDelay, 350) : this.flushDelay)
    }
  }

  private saveBackup() {
    if (this.queue.length === 0) {
      customSessionStorage.removeItem(this.backupKey)
    } else {
      customSessionStorage.setItem(
        this.backupKey,
        this.queue.map(({ update, undo, track }) => ({ update, undo, track }))
      )
    }
  }
}
