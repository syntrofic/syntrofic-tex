const assert = require('node:assert/strict')
const fs = require('node:fs/promises')

const [playwrightDirectory, executablePath, baseURL, encoded] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)
const projects = JSON.parse(encoded)
const draft = 'Browser trash draft'
const shared = 'Browser shared draft'

const link = (page, name) => page.getByRole('link', { name, exact: true })
const checkbox = (page, project) => page.getByRole('checkbox', { name: `Select ${project}`, exact: true })
const toolbar = page => page.getByRole('toolbar', { name: 'Selected projects' })

async function signIn(browser, session) {
  const context = await browser.newContext({ baseURL, locale: 'en-US', viewport: { width: 1440, height: 900 } })
  await context.route('**/*', route => new URL(route.request().url()).origin === baseURL
    ? route.continue() : route.abort())
  await context.addCookies([{ name: 'syntrofic_tex_session', value: session, url: baseURL, httpOnly: true }])
  return context
}

async function action(page, label, method, path, status, confirm = true) {
  const response = page.waitForResponse(result => result.request().method() === method && new URL(result.url()).pathname === path)
  await toolbar(page).getByRole('button', { name: label, exact: true }).click()
  if (confirm) await page.getByRole('dialog').getByRole('button', { name: 'Confirm', exact: true }).click()
  assert.equal((await response).status(), status)
}

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const owner = await signIn(browser, process.env.SYNTROFIC_TEX_TRASH_TEST_OWNER_SESSION)
    const page = await owner.newPage()
    await page.goto('/project/owned')
    await checkbox(page, draft).check()
    await checkbox(page, shared).check()
    const [download] = await Promise.all([
      page.waitForEvent('download'),
      toolbar(page).getByRole('button', { name: 'Download', exact: true }).click(),
    ])
    assert.equal(download.suggestedFilename(), 'Overleaf Projects (2 items).zip')
    const zip = await fs.readFile(await download.path())
    assert.equal(zip.subarray(0, 4).toString('hex'), '504b0304')
    assert.ok(zip.includes(Buffer.from(`${draft}.zip`)) && zip.includes(Buffer.from(`${shared}.zip`)))

    const draftPath = `/project/${projects[draft]}`
    await checkbox(page, draft).check()
    await action(page, 'Trash', 'POST', `${draftPath}/trash`, 200)
    await link(page, draft).waitFor({ state: 'hidden' })
    await page.goto('/project/trashed')
    await checkbox(page, draft).check()
    await action(page, 'Restore', 'DELETE', `${draftPath}/trash`, 200, false)
    await link(page, draft).waitFor({ state: 'hidden' })

    const member = await signIn(browser, process.env.SYNTROFIC_TEX_TRASH_TEST_MEMBER_SESSION)
    const memberPage = await member.newPage()
    await memberPage.goto('/project/shared')
    const sharedPath = `/project/${projects[shared]}`
    await checkbox(memberPage, shared).check()
    await action(memberPage, 'Trash', 'POST', `${sharedPath}/trash`, 200)
    await memberPage.goto('/project/trashed')
    await checkbox(memberPage, shared).check()
    assert.equal(await toolbar(memberPage).getByRole('button', { name: 'Delete', exact: true }).count(), 0)
    await action(memberPage, 'Leave', 'POST', `${sharedPath}/leave`, 204)
    await link(memberPage, shared).waitFor({ state: 'hidden' })

    const editor = await member.newPage()
    let markRevoked
    const revoked = new Promise(resolve => { markRevoked = resolve })
    editor.on('websocket', socket => socket.on('framereceived', ({ payload }) => {
      if (String(payload).includes('project:access:revoked')) markRevoked()
    }))
    await editor.goto(draftPath)
    await editor.locator('.cm-content').first().waitFor()

    await page.goto('/project')
    await link(page, shared).waitFor()
    await checkbox(page, draft).check()
    await action(page, 'Trash', 'POST', `${draftPath}/trash`, 200)
    await page.goto('/project/trashed')
    await checkbox(page, draft).check()
    await action(page, 'Delete', 'DELETE', draftPath, 200)
    await link(page, draft).waitFor({ state: 'hidden' })
    await revoked
    assert.equal((await member.request.get(`${draftPath}/download/zip`)).status(), 404)
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
