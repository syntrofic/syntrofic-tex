import assert from 'node:assert/strict'
import { execFile, spawn } from 'node:child_process'
import { once } from 'node:events'
import { mkdtemp, rm } from 'node:fs/promises'
import { tmpdir } from 'node:os'
import { join } from 'node:path'
import { createInterface } from 'node:readline'
import { test } from 'node:test'
import { promisify } from 'node:util'
import { chromium } from 'playwright-core'

const run = promisify(execFile)

async function startServer(t) {
  const temp = await mkdtemp(join(tmpdir(), 'syntrofic-tex-collab-'))
  t.after(() => rm(temp, { recursive: true, force: true }))
  const command = join(temp, 'collab')
  await run(process.env.GO ?? 'go', ['build', '-o', command, './cmd/server'])
  const server = spawn(command, ['-addr', '127.0.0.1:0'], { stdio: ['ignore', 'ignore', 'pipe'] })
  const exited = once(server, 'exit')
  t.after(async () => {
    if (server.exitCode === null && server.signalCode === null) server.kill()
    await exited
  })
  for await (const line of createInterface({ input: server.stderr })) {
    const label = 'collaboration test fixture: '
    if (line.includes(label)) return line.slice(line.indexOf(label) + label.length)
    throw new Error(line)
  }
  throw new Error('Go collaboration server exited without announcing a URL')
}

function waitForConnection(page, state) {
  return page.locator(`#status[data-connection="${state}"]`).waitFor({ timeout: 10000 })
}

function waitForText(page, text) {
  return page.waitForFunction(value => document.querySelector('.cm-content').textContent === value, text)
}

async function append(page, value) {
  await page.locator('.cm-content').focus()
  await page.keyboard.press('End')
  await page.keyboard.insertText(value)
}

test('Go/Wasm editors converge after concurrent Unicode edits and reconnect', { timeout: 45000 }, async t => {
  const url = await startServer(t)
  const browser = await chromium.launch({ channel: 'chrome', headless: true })
  t.after(() => browser.close())
  const alice = await browser.newPage()
  const bob = await browser.newPage()
  const errors = []
  for (const page of [alice, bob]) page.on('pageerror', error => errors.push(error.message))

  let offline = false
  let aliceSocket
  await alice.routeWebSocket('**/ws/acceptance', socket => {
    if (offline) {
      void socket.close()
      return
    }
    aliceSocket = socket
    socket.connectToServer()
  })
  await Promise.all([alice, bob].map(page => page.goto(`${url}/?room=acceptance`)))
  await Promise.all([alice, bob].map(page => waitForConnection(page, 'synced')))

  await append(alice, '中😀文')
  await waitForText(bob, '中😀文')

  offline = true
  await aliceSocket.close()
  await waitForConnection(alice, 'connecting')
  await append(alice, '甲📝')
  await waitForText(alice, '中😀文甲📝')
  await append(bob, '乙🚀')
  await waitForText(bob, '中😀文乙🚀')

  offline = false
  await waitForConnection(alice, 'synced')
  await Promise.all([alice, bob].map(page => page.waitForFunction(() => {
    const text = document.querySelector('.cm-content').textContent
    return text === '中😀文甲📝乙🚀' || text === '中😀文乙🚀甲📝'
  })))
  const merged = await alice.locator('.cm-content').textContent()
  await waitForText(bob, merged)

  await bob.keyboard.press(process.platform === 'darwin' ? 'Meta+z' : 'Control+z')
  await Promise.all([alice, bob].map(page => waitForText(page, '中😀文甲📝')))

  await alice.locator('.cm-content').focus()
  await alice.keyboard.press('Home')
  await alice.keyboard.press('ArrowRight')
  await alice.keyboard.press('Shift+ArrowRight')
  await alice.keyboard.insertText('🌿')
  await Promise.all([alice, bob].map(page => waitForText(page, '中🌿文甲📝')))
  const applyMs = await alice.locator('#status').getAttribute('data-local-edit-ms')
  assert.ok(applyMs !== null && Number.isFinite(Number(applyMs)))
  t.diagnostic(`Go/Wasm local edit bridge, final UTF-16 replacement: ${applyMs} ms`)
  assert.deepEqual(errors, [])
})
