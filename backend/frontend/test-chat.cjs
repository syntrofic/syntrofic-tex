const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL, projectID] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)
const projectURL = baseURL + '/project/' + projectID
const messagesURL = projectURL + '/messages'

async function openEditor(browser, session) {
  const context = await browser.newContext({
    viewport: { width: 1440, height: 1000 },
    locale: 'en-US',
  })
  await context.addCookies([{
    name: 'syntrofic_tex_session',
    value: session,
    url: baseURL,
    httpOnly: true,
    sameSite: 'Lax',
  }])
  return context.newPage()
}

function chatMessage(page, content) {
  return page.locator('.message-container').filter({ hasText: content })
}

async function openMessageMenu(page, content) {
  const message = chatMessage(page, content)
  await message.hover()
  await message.locator('.message-dropdown-menu-btn').click()
}

async function openChat(page) {
  const capabilities = await page.locator('meta[name="ol-capabilities"]').getAttribute('content')
  assert.ok(JSON.parse(capabilities).includes('chat'), `chat capability missing from ${capabilities}`)
  if (!(await page.locator('#chat-input').isVisible())) {
    const tab = page.locator('#ide-rail-tabs-tab-chat, [data-rr-ui-event-key="chat"]')
    try {
      await tab.click({ timeout: 10000 })
    } catch (error) {
      const rail = await page.locator('.ide-rail').innerHTML({ timeout: 1000 }).catch(() => '')
      throw new Error(error.message + '\nRails: ' + rail.slice(0, 5000))
    }
  }
  await page.locator('#chat-input').waitFor()
}

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const owner = await openEditor(browser, process.env.SYNTROFIC_TEX_CHAT_TEST_OWNER)
    const member = await openEditor(browser, process.env.SYNTROFIC_TEX_CHAT_TEST_MEMBER)
    const restricted = await openEditor(browser, process.env.SYNTROFIC_TEX_CHAT_TEST_RESTRICTED)
    const leakedEvents = []
    const errors = []
    for (const page of [owner, member, restricted]) {
      page.on('pageerror', error => errors.push(error.stack))
    }
    restricted.on('websocket', socket => {
      socket.on('framereceived', ({ payload }) => {
        if (typeof payload === 'string' && /(new-chat-message|edit-global-message|delete-global-message)/.test(payload)) {
          leakedEvents.push(payload)
        }
      })
    })
    await Promise.all([owner, member, restricted].map(page => page.goto(projectURL)))
    await restricted.locator('.cm-content').waitFor()
    assert.equal(await restricted.getByRole('tab', { name: 'Chat', exact: true }).count(), 0)
    assert.equal((await restricted.request.get(messagesURL)).status(), 403)

    await Promise.all([openChat(owner), openChat(member)])
    const sent = '浏览器实时聊天🧪'
    const edited = '浏览器确认已编辑🧪'
    const input = owner.locator('#chat-input')
    await input.fill(sent)
    const sendResponse = owner.waitForResponse(response =>
      response.url() === messagesURL && response.request().method() === 'POST'
    )
    await input.press('Enter')
    assert.equal((await sendResponse).status(), 204)
    await chatMessage(member, sent).waitFor()
    await owner.locator('.message-container:not(.pending-message)')
      .filter({ hasText: sent }).waitFor()

    await openMessageMenu(owner, sent)
    await owner.getByRole('menuitem', { name: 'Edit', exact: true }).click()
    await owner.locator('.message-content textarea').fill(edited)
    const editResponse = owner.waitForResponse(response =>
      response.url().startsWith(messagesURL + '/') && response.url().endsWith('/edit')
    )
    await owner.locator('.message-content').getByRole('button', { name: 'Save', exact: true }).click()
    assert.equal((await editResponse).status(), 204)
    await chatMessage(member, edited).locator('.message-edited').waitFor()

    await member.reload()
    await openChat(member)
    await chatMessage(member, edited).locator('.message-edited').waitFor()
    await openMessageMenu(owner, edited)
    await owner.getByRole('menuitem', { name: 'Delete', exact: true }).click()
    const deleteResponse = owner.waitForResponse(response =>
      response.url().startsWith(messagesURL + '/') && response.request().method() === 'DELETE'
    )
    await owner.getByRole('dialog').getByRole('button', { name: 'OK', exact: true }).click()
    assert.equal((await deleteResponse).status(), 204)
    await chatMessage(member, edited).waitFor({ state: 'detached' })
    const persisted = await (await member.request.get(messagesURL)).json()
    assert.ok(persisted.every(message => message.content !== edited))
    assert.deepEqual(leakedEvents, [])
    assert.deepEqual(errors, [])
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
