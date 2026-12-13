const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL, userID, projectID, projectName, deletedDocument] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({
      baseURL, viewport: { width: 1440, height: 900 }, locale: 'en-US',
    })
    await context.addCookies([{
      name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_ADMIN_TEST_SESSION,
      url: baseURL, httpOnly: true, sameSite: 'Lax',
    }])
    const page = await context.newPage()
    await page.goto('/admin/user')
    const users = page.locator('#admin-users-root')
    await users.locator('a[href="/admin/user/' + userID + '"]').first().click()
    await page.waitForURL('**/admin/user/' + userID)
    const account = page.locator('#admin-user-root')
    await account.getByText('Local project customer', { exact: false }).first().waitFor()
    await account.getByRole('tab', { name: 'Features', exact: true }).click()
    await account.getByRole('button', { name: 'Edit', exact: true }).click()
    const timeout = account.locator('#admin-user-feature-compileTimeout')
    assert.ok(Number(await timeout.inputValue()) > 0)
    await timeout.fill('96')
    await account.locator('#admin-user-feature-trackChanges').uncheck()
    await account.locator('#admin-user-feature-versioning').uncheck()
    assert.equal(await account.locator('#admin-user-feature-gitBridge').count(), 1)
    const update = page.waitForResponse(response =>
      response.request().method() === 'POST' && response.url().endsWith(`/admin/user/${userID}/update`)
    )
    await account.getByRole('button', { name: 'Save', exact: true }).click()
    const saved = await update
    assert.equal(saved.status(), 200)
    assert.deepEqual((await saved.json()).features, {
      compileTimeout: 96, versioning: false, trackChanges: false, collaborators: -1,
      symbolPalette: true, gitBridge: true, dropbox: true, github: true, gitlab: true, gitea: true, zotero: true, mendeley: true,
    })
    await account.getByText('96s', { exact: true }).waitFor()
    const projectsLoaded = page.waitForResponse(response => response.url().includes('/admin/projects/list'))
    await page.goto('/admin/project')
    assert.equal((await projectsLoaded).status(), 200)
    await page.locator('#admin-projects-root').getByRole('link', { name: projectName, exact: true }).click()
    await page.waitForURL('**/admin/project/' + projectID)
    const project = page.locator('#admin-project-root')
    await project.getByText(projectName, { exact: true }).first().waitFor()

    await project.getByRole('tab', { name: 'Deleted files', exact: true }).click()
    await project.getByText('Deleted browser chapter.tex', { exact: true }).waitFor()
    await project.getByRole('button', { name: 'Restore file', exact: true }).click()
    const restore = page.waitForResponse(response =>
      response.request().method() === 'POST' &&
      response.url().endsWith(`/admin/project/${projectID}/doc/${deletedDocument}/restore`)
    )
    await page.getByRole('dialog').getByRole('button', { name: 'Restore file', exact: true }).click()
    const restored = await restore
    assert.equal(restored.status(), 200)
    const copy = await restored.json()
    assert.notEqual(copy.id, deletedDocument)
    assert.match(copy.name, /^Deleted browser chapter-\d{8}-\d{9}\.tex$/)
    await project.getByText(`/${copy.name}`).waitFor()
    const owner = await browser.newContext({ baseURL })
    try {
      await owner.addCookies([{
        name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_ADMIN_TEST_OWNER_SESSION,
        url: baseURL, httpOnly: true, sameSite: 'Lax',
      }])
      const download = await owner.request.get(`/project/${projectID}/doc/${copy.id}/download`)
      assert.equal(download.status(), 200)
      assert.equal(await download.text(), 'Historical browser test document')
      const editor = await owner.newPage()
      const joined = new Promise(resolve => {
        editor.on('websocket', socket => {
          socket.on('framereceived', ({ payload }) => {
            if (typeof payload !== 'string' || !payload.startsWith('5:::')) return
            const { name, args } = JSON.parse(payload.slice(4))
            if (name === 'joinProjectResponse') resolve(args[0].project)
          })
        })
      })
      await editor.goto(`/project/${projectID}`)
      const compileSettings = JSON.parse(await editor.getAttribute('meta[name="ol-compileSettings"]', 'content'))
      assert.equal(compileSettings.compileTimeout, 96)
      const state = await Promise.race([
        joined,
        editor.waitForTimeout(10000).then(() => { throw new Error('Editor did not connect') }),
      ])
      assert.equal(state.features.versioning, false)
      assert.equal(state.features.trackChanges, false)
      assert.equal(state.features.trackChangesVisible, true)
    } finally {
      await owner.close()
    }

    await project.getByRole('button', { name: 'Delete', exact: true }).click()
    const deleted = page.waitForResponse(response =>
      response.request().method() === 'DELETE' && response.url().endsWith(`/admin/project/${projectID}`)
    )
    await page.getByRole('dialog').getByRole('button', { name: 'Delete', exact: true }).click()
    assert.equal((await deleted).status(), 200)

    await project.getByRole('button', { name: 'Delete permanently', exact: true }).click()
    const purged = page.waitForResponse(response =>
      response.request().method() === 'DELETE' && response.url().endsWith(`/admin/project/${projectID}/purge`)
    )
    await page.getByRole('dialog').getByRole('button', { name: 'Delete permanently', exact: true }).click()
    assert.equal((await purged).status(), 200)
    await page.waitForURL(`**/admin/user/${userID}#projects`)
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
