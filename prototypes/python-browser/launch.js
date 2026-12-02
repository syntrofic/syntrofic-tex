globalThis.probe = new Promise(resolve => {
  const worker = new Worker('/worker.js', { type: 'module' })
  worker.onmessage = event => resolve(event.data)
  worker.onerror = event => resolve({ error: event.message })
})
