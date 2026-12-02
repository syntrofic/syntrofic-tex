import { Annotation, Compartment, EditorState } from '@codemirror/state'
import { EditorView, keymap } from '@codemirror/view'

const status = document.querySelector('#status')
const incoming = Annotation.define()
const editing = new Compartment()
let peer

function showError(message) {
  status.textContent = message
  status.dataset.connection = 'error'
}

const view = new EditorView({
  parent: document.querySelector('#editor'),
  extensions: [
    EditorView.contentAttributes.of({ 'aria-label': 'LaTeX 正文' }),
    EditorView.lineWrapping,
    editing.of(EditorState.readOnly.of(true)),
    keymap.of([
      { key: 'Mod-z', run: () => peer?.undo() ?? false },
      { key: 'Mod-Shift-z', run: () => peer?.redo() ?? false },
      { key: 'Mod-y', run: () => peer?.redo() ?? false },
    ]),
    EditorView.updateListener.of(update => {
      if (!peer || !update.docChanged ||
          update.transactions.some(transaction => transaction.annotation(incoming))) return
      const changes = []
      update.changes.iterChanges((from, to, _fromAfter, _toAfter, inserted) => {
        changes.push({ from, to, insert: inserted.toString() })
      })
      const start = performance.now()
      const error = peer.apply(changes)
      status.dataset.localEditMs = (performance.now() - start).toFixed(2)
      if (error) showError(error)
    }),
  ],
})

async function start() {
  const room = new URLSearchParams(location.search).get('room') ?? 'sample'
  if (!/^[A-Za-z0-9_-]{1,40}$/.test(room)) {
    showError('无效的文档名称')
    return
  }
  const go = new Go()
  const wasm = await WebAssembly.instantiateStreaming(fetch('/collaboration.wasm'), go.importObject)
  void go.run(wasm.instance).catch(error => showError(error.message))
  const protocol = location.protocol === 'https:' ? 'wss:' : 'ws:'
  const session = globalThis.startCollaboration(
    protocol + '//' + location.host + '/ws', room,
    changes => {
      try {
        view.dispatch({ changes, annotations: incoming.of(true) })
      } catch (error) {
        showError(error.message)
      }
    },
    synced => {
      status.textContent = synced ? '已同步' : '连接中，将继续重试'
      status.dataset.connection = synced ? 'synced' : 'connecting'
    },
  )
  if (typeof session === 'string') throw new Error(session)
  peer = session
  view.dispatch({ effects: editing.reconfigure(EditorState.readOnly.of(false)) })
}

start().catch(error => showError(error.message))
