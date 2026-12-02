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

async function verifyEditorSave(page, path) {
  await page.locator('.cm-content .cm-line').last().click()
  await page.keyboard.press('End')
  await page.keyboard.press('Enter')
  await page.keyboard.insertText(project.saveMarker)
  await page.waitForFunction(async ({ download, marker }) => {
    const response = await fetch(download, { cache: 'no-store' })
    return response.ok && (await response.text()).includes(marker)
  }, {
    download: path + '/doc/' + encodeURIComponent(project.rootDoc_id) + '/download',
    marker: project.saveMarker,
  }, { polling: 250, timeout: 10000 })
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
    page.on('pageerror', error => pageErrors.push(error.stack))
    page.on('console', message => {
      if (message.type() === 'error') consoleErrors.push(message.text())
    })
    page.on('response', response => {
      if (response.url().startsWith(baseURL) && response.status() >= 400) {
        unexpected.push(response.status() + ' ' + response.url())
      }
    })
    if (!session) await mockEditorSession(page, path, events)

    await page.goto(baseURL + path)
    assert.equal(await page.getAttribute('meta[name="ol-project_id"]', 'content'), project._id)
    assert.equal(await page.getAttribute('meta[name="ol-projectName"]', 'content'), project.name)
    assert.ok(JSON.parse(await page.getAttribute('meta[name="ol-compileSettings"]', 'content')).compileTimeout > 0)
    assert.equal(await page.locator('#main-stylesheet').evaluate(link => Boolean(link.sheet)), true)
    try {
      await page.locator('.cm-content').getByText(expectedLine, { exact: true }).waitFor({ timeout: 15000 })
      if (session && project.saveMarker) {
        peer = await context.newPage()
        peer.on('pageerror', error => pageErrors.push(error.stack))
        peer.on('console', message => {
          if (message.type() === 'error') consoleErrors.push(message.text())
        })
        await peer.goto(baseURL + path)
        await peer.locator('.cm-content').getByText(expectedLine, { exact: true }).waitFor({ timeout: 15000 })
        await verifyEditorSave(page, path)
        await peer.locator('.cm-content').getByText(project.saveMarker, { exact: true }).waitFor({ timeout: 15000 })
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
    assert.deepEqual(pageErrors, [])
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
