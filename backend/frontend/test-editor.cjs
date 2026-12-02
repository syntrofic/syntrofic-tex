const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL, metadata] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)
const project = JSON.parse(metadata)
const session = process.env.SYNTROFIC_TEX_BROWSER_TEST_SESSION
const expectedLine = project.expectedLine || 'Local TeX fixture'

async function mockEditorSession(page, path, events) {
  const lines = ['\\documentclass{article}', '\\begin{document}', expectedLine, '\\end{document}']
  await page.route(url => url.pathname === '/socket.io/1/', route => route.fulfill({
    contentType: 'text/plain',
    body: 'local-editor-session:60:60:websocket',
  }))
  await page.routeWebSocket('**/socket.io/1/websocket/**', socket => {
    socket.onMessage(packet => {
      if (typeof packet !== 'string') return
      if (packet.startsWith('2:')) {
        socket.send(packet)
        return
      }
      const match = /^5:(\d+)\+?::(.+)$/.exec(packet)
      if (!match) return
      const [, id, encoded] = match
      const { name, args } = JSON.parse(encoded)
      events.push(name)
      if (name === 'joinDoc') {
        assert.equal(args[0], project.rootDoc_id)
        socket.send('6:::' + id + '+' + JSON.stringify([
          null, lines, 0, [], { changes: [], comments: [] }, 'sharejs-text-ot', {},
        ]))
      } else {
        socket.send('6:::' + id + '+' + JSON.stringify([null, []]))
      }
    })
    socket.send('1::')
    socket.send('5:::' + JSON.stringify({
      name: 'joinProjectResponse',
      args: [{ project, permissionsLevel: 'owner', protocolVersion: 1, publicId: 'local-editor' }],
    }))
  })
  await page.route(url => url.pathname === path + '/metadata', route => route.fulfill({ json: {} }))
  await page.route(url => url.pathname === path + '/changes/users', route => route.fulfill({ json: [] }))
  await page.route(url => url.pathname === path + '/flush', route => route.fulfill({ status: 204 }))
  await page.route(url => url.pathname === path + '/latest/history', route => route.fulfill({
    json: { chunk: { startVersion: 0, history: { snapshot: { files: { 'main.tex': { content: lines.join('\n') } } }, changes: [] } } },
  }))
  await page.route(url => url.pathname === path + '/changes', route => route.fulfill({
    json: { changes: [], hasMore: false },
  }))
  await page.route(url => url.pathname === '/system/features', route => route.fulfill({ json: [] }))
  await page.route(url => url.pathname === path + '/messages', route => route.fulfill({ json: [] }))
  await page.route(url => url.pathname === path + '/compile', route => route.fulfill({
    json: { status: 'failure', outputFiles: [] },
  }))
  await page.route(url => url.pathname === '/system/messages', route => route.fulfill({ json: [] }))
  await page.route(url => url.pathname === '/event', route => route.fulfill({ status: 204 }))
}

async function editMarker(page, marker) {
  await page.locator('.cm-content .cm-line').last().click()
  await page.keyboard.press('End')
  await page.keyboard.press('Enter')
  await page.keyboard.insertText(marker)
}

async function verifyFileTreeSync(page, peer, projectPath) {
  const csrf = await page.getAttribute('meta[name="ol-csrfToken"]', 'content')
  const send = (method, suffix, data) => page.request.fetch(baseURL + projectPath + suffix, {
    method, data, headers: { 'X-CSRF-Token': csrf },
  })
  const folder = await send('POST', '/folder', { name: '协作章节' })
  assert.equal(folder.status(), 200)
  const folderId = (await folder.json())._id
  const newDoc = await send('POST', '/doc', { name: '协作校验.tex' })
  assert.equal(newDoc.status(), 200)
  const docId = (await newDoc.json())._id
  const peerEntry = name => peer.getByTestId('file-tree').getByRole('treeitem', { name, exact: true })
  await peerEntry('协作校验.tex').waitFor({ state: 'visible' })
  await peerEntry('协作章节').waitFor({ state: 'visible' })
  const docPath = '/doc/' + docId
  assert.equal((await send('POST', docPath + '/rename', { name: '校验完成.tex' })).status(), 204)
  await peerEntry('校验完成.tex').waitFor({ state: 'visible' })
  assert.equal((await send('POST', docPath + '/move', { folder_id: folderId })).status(), 204)
  await peerEntry('校验完成.tex').waitFor({ state: 'hidden' })
  await peerEntry('协作章节').getByText('协作章节', { exact: true }).click()
  await peerEntry('校验完成.tex').waitFor({ state: 'visible' })
  assert.equal((await send('DELETE', docPath)).status(), 204)
  await peerEntry('校验完成.tex').waitFor({ state: 'hidden' })
}

async function verifyPDFTools(page, projectPath) {
  const preview = page.getByTestId('pdfjs-viewer-inner')
  const heading = preview.locator('.textLayer').getByText('Introduction', { exact: true })
  await heading.waitFor({ state: 'visible', timeout: 30000 })
  await page.locator('.cm-content').getByText(expectedLine, { exact: true }).click()
  const responseFor = action => page.waitForResponse(response =>
    new URL(response.url()).pathname === projectPath + action)
  const [forward] = await Promise.all([
    responseFor('/sync/code'),
    page.getByRole('button', { name: 'Go to code location in PDF' }).click(),
  ])
  assert.equal(forward.status(), 200)
  assert.ok((await forward.json()).pdf.length > 0)
  const [reverse] = await Promise.all([
    responseFor('/sync/pdf'),
    heading.dblclick(),
  ])
  assert.equal(reverse.status(), 200)
  assert.equal((await reverse.json()).code[0].file, 'main.tex')
  await page.getByRole('button', { name: 'File', exact: true }).click()
  const [wordCount] = await Promise.all([
    responseFor('/wordcount'),
    page.getByRole('menuitem', { name: 'Word count', exact: true }).click(),
  ])
  assert.equal(wordCount.status(), 200)
  const modal = page.getByTestId('word-count-modal')
  await modal.getByText('Total Words:', { exact: true }).waitFor({ state: 'visible' })
  await modal.getByRole('button', { name: 'Close', exact: true }).last().click()
}

async function verifySymbolPalette(page) {
  await page.locator('.cm-content').getByText(expectedLine, { exact: true }).click()
  await page.keyboard.press('End')
  await page.getByRole('button', { name: 'Insert symbol', exact: true }).click()
  const palette = page.locator('.symbol-palette')
  await palette.getByRole('option', { name: 'Lowercase Greek letter alpha', exact: true }).click()
  await waitForMarkers(page, ['\\alpha'])
  await palette.getByRole('button', { name: 'Close', exact: true }).click()
  await page.keyboard.press('ControlOrMeta+z')
  await waitForMarkers(page, [], ['\\alpha'])
}

async function verifyEditorSave(page, path, markers, removed = []) {
  await page.waitForFunction(async ({ download, markers, removed }) => {
    const response = await fetch(download, { cache: 'no-store' })
    if (!response.ok) return false
    const content = await response.text()
    return markers.every(marker => content.split(marker).length === 2) &&
      removed.every(marker => !content.includes(marker))
  }, {
    download: path + '/doc/' + encodeURIComponent(project.rootDoc_id) + '/download',
    markers,
    removed,
  }, { polling: 250, timeout: 10000 })
}

async function waitForMarkers(page, markers, removed = []) {
  await page.waitForFunction(({ markers, removed }) => {
    const content = document.querySelector('.cm-content')?.textContent || ''
    return markers.every(marker => content.split(marker).length === 2) &&
      removed.every(marker => !content.includes(marker))
  }, { markers, removed }, { timeout: 15000 })
}

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({
      viewport: { width: 1400, height: 900 },
      colorScheme: 'light',
      locale: 'en-US',
    })
    const page = await context.newPage()
    const path = '/project/' + project._id
    const editorURL = baseURL + path + (process.env.SYNTROFIC_TEX_BROWSER_DEBUG ? '?debug=true' : '')
    const anonymous = await page.request.get(baseURL + path, { maxRedirects: 0 })
    assert.equal(anonymous.status(), 303)

    if (session) {
      assert.ok(project.expectedLine, 'the product browser test requires expectedLine')
      if (project.saveMarker) assert.ok(project.rootDoc_id, 'the save test requires rootDoc_id')
      await context.addCookies([{
        name: 'syntrofic_tex_session', value: session, url: baseURL,
        httpOnly: true, sameSite: 'Lax',
      }])
    } else {
      await context.addCookies([{ name: 'local-editor-author', value: 'yes', url: baseURL }])
      const absent = await page.request.get(baseURL + '/project/6a0000000000000000000009')
      assert.equal(absent.status(), 404)
    }

    const pageErrors = []
    const consoleErrors = []
    const unexpected = []
    const events = []
    let peer
    const connections = []
    let heldEdits
    const monitor = editor => {
      editor.on('pageerror', error => pageErrors.push(error.stack))
      editor.on('console', message => {
        if (message.type() === 'error' ||
          (process.env.SYNTROFIC_TEX_BROWSER_DEBUG && message.text().includes('error'))) {
          consoleErrors.push(message.text())
        }
      })
      editor.on('response', response => {
        if (response.url().startsWith(baseURL) && response.status() >= 400) {
          unexpected.push(response.status() + ' ' + response.url())
        }
      })
      if (process.env.SYNTROFIC_TEX_BROWSER_DEBUG) {
        editor.on('request', request => {
          if (new URL(request.url()).pathname === '/error/client') {
            consoleErrors.push(request.postData())
          }
        })
      }
    }
    monitor(page)
    if (!session) {
      await mockEditorSession(page, path, events)
    } else {
      await page.routeWebSocket('**/socket.io/1/websocket/**', client => {
        const server = client.connectToServer()
        connections.push(client)
        client.onMessage(packet => {
          if (heldEdits && typeof packet === 'string' && packet.includes('"name":"applyWasmUpdate"')) {
            heldEdits()
          } else {
            server.send(packet)
          }
        })
      })
    }

    await page.goto(editorURL)
    assert.equal(await page.getAttribute('meta[name="ol-project_id"]', 'content'), project._id)
    assert.equal(await page.getAttribute('meta[name="ol-projectName"]', 'content'), project.name)
    assert.ok(JSON.parse(await page.getAttribute('meta[name="ol-compileSettings"]', 'content')).compileTimeout > 0)
    assert.equal(await page.locator('#main-stylesheet').evaluate(link => Boolean(link.sheet)), true)
    try {
      await page.locator('.cm-content').getByText(expectedLine, { exact: true }).waitFor({ timeout: 15000 })
      await page.waitForFunction(() =>
        document.body.dataset.theme === 'light' && !document.body.dataset.initialTheme)
      if (session && project.saveMarker) {
        if (process.env.SYNTROFIC_TEX_PRODUCT_TEST_REAL_COMPILE === '1') {
          await verifyPDFTools(page, path)
        }
        await verifySymbolPalette(page)
        peer = await context.newPage()
        monitor(peer)
        await peer.goto(editorURL)
        await peer.locator('.cm-content').getByText(expectedLine, { exact: true }).waitFor({ timeout: 15000 })
        const usingWasm = await page.evaluate(() => typeof window.newSyntroficTextDocument === 'function')
        const wasmAsset = await page.request.head(baseURL + '/static/syntrofic-tex/editor.wasm')
        if (wasmAsset.ok()) {
          assert.ok(usingWasm, 'the original editor must use the Go document replica')
        }
        if (usingWasm) {
          const first = '% 并发编辑甲'
          const second = '% 并发编辑乙'
          await Promise.all([editMarker(page, first), editMarker(peer, second)])
          await verifyEditorSave(peer, path, [first, second])
          await Promise.all([waitForMarkers(page, [first, second]), waitForMarkers(peer, [first, second])])

          await page.keyboard.press('ControlOrMeta+z')
          await verifyEditorSave(peer, path, [second], [first])
          await waitForMarkers(peer, [second], [first])
          await page.keyboard.press('ControlOrMeta+Shift+z')
          await verifyEditorSave(peer, path, [first, second])
          await waitForMarkers(peer, [first, second])

          const offline = '% 重连保留本地编辑'
          const remote = '% 断线期间保存远端编辑'
          const held = new Promise(resolve => { heldEdits = resolve })
          await editMarker(page, offline)
          let timeout
          try {
            await Promise.race([
              held,
              new Promise((_, reject) => {
                timeout = setTimeout(() => reject(new Error('No Wasm update was sent')), 10000)
              }),
            ])
          } finally {
            clearTimeout(timeout)
          }
          await editMarker(peer, remote)
          await verifyEditorSave(peer, path, [remote])
          heldEdits = undefined
          connections.at(-1).close({ code: 1012, reason: 'local reconnect test' })
          await verifyEditorSave(peer, path, [first, second, offline, remote])
          await Promise.all([waitForMarkers(page, [offline, remote]), waitForMarkers(peer, [offline, remote])])
          assert.ok(connections.length >= 2, 'the edit should survive a fresh socket')

          const recovered = '% 刷新保留本地编辑'
          heldEdits = () => {}
          await editMarker(page, recovered)
          await page.reload()
          heldEdits = undefined
          await verifyEditorSave(peer, path, [first, second, offline, remote, recovered])
          await Promise.all([waitForMarkers(page, [recovered]), waitForMarkers(peer, [recovered])])
        } else {
          await editMarker(page, project.saveMarker)
          await verifyEditorSave(page, path, [project.saveMarker])
          await waitForMarkers(peer, [project.saveMarker])
        }
        await verifyFileTreeSync(page, peer, path)
        await require('./test-editor-upload.cjs')(page, peer, path, project.rootDoc_id)
        await peer.close()
      }
    } catch (error) {
      const editorText = await page.locator('.cm-content').textContent({ timeout: 1000 }).catch(() => '')
      const peerText = peer && !peer.isClosed()
        ? await peer.locator('.cm-content').textContent({ timeout: 1000 }).catch(() => '')
        : ''
      throw new Error(error.message + '\nPage Errors: ' + pageErrors + '\nConsole Errors: ' + consoleErrors + '\nEvents: ' + events + '\nResponses: ' + unexpected + '\nEditor: ' + editorText.slice(0, 1600) + '\nPeer: ' + peerText.slice(0, 1600))
    }
    if (!session) assert.ok(events.includes('joinDoc'))
    assert.deepEqual(pageErrors, [], [...pageErrors, ...consoleErrors, ...unexpected].join('\n'))
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
