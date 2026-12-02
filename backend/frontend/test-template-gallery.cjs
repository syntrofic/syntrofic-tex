const assert = require('node:assert/strict')
const [playwrightDirectory, executablePath, baseURL, metadata] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)
const fixture = JSON.parse(metadata)

async function browserPage(browser, testSession) {
  const context = await browser.newContext({ baseURL, viewport: { width: 1460, height: 950 } })
  if (testSession) {
    await context.addCookies([{ name: 'syntrofic_tex_session', value: testSession, url: baseURL }])
  }
  const page = await context.newPage()
  page.setDefaultTimeout(11000)
  page.on('pageerror', error => console.error('browser page error', error.message))
  page.on('response', response => {
    if (response.status() >= 400 && /\/template|\/compile/.test(response.url())) {
      console.error(response.request().method(), response.status(), response.url())
    }
  })
  return page
}

async function openEditor(page, project) {
  assert.equal((await page.goto(baseURL + '/project/' + project)).status(), 200)
  await page.locator('.cm-content').waitFor()
}

async function run() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const [guest, manager, reader] = await Promise.all([
      browserPage(browser),
      browserPage(browser, process.env.SYNTROFIC_TEX_TEMPLATE_TEST_MANAGER),
      browserPage(browser, process.env.SYNTROFIC_TEX_TEMPLATE_TEST_READER),
    ])
    await openEditor(manager, fixture.source)
    assert.equal(await manager.locator('meta[name="ol-showTemplatesServerPro"]').getAttribute('content'), '')
    const compile = manager.locator('.compile-button-group button').first()
    await compile.waitFor({ timeout: 30000 })
    if (await compile.isEnabled()) {
      await compile.click()
    }
    await manager.getByRole('button', { name: 'File', exact: true }).click()
    await manager.getByRole('menuitem', { name: 'Manage Template' }).click({ timeout: 30000 })
    await manager.locator('#form-author').fill('Publication author')
    await manager.locator('#form-description').fill('A **published** project')
    await Promise.all([
      manager.waitForURL(/\/template\/[0-9a-f]{24}$/),
      manager.locator('#submit-publish-template').click(),
    ])
    const detailURL = manager.url()
    const slug = new URL(detailURL).pathname.split('/').pop()
    await manager.getByRole('heading', { name: fixture.name, exact: true }).waitFor()

    await guest.goto(baseURL + '/templates')
    await guest.getByRole('menuitem', { name: 'Sign in or Sign up', exact: true }).waitFor()
    await guest.getByRole('link', { name: fixture.name, exact: false }).first().click()
    await guest.waitForURL(detailURL)
    await guest.getByRole('heading', { name: fixture.name, exact: true }).waitFor()
    assert.equal(await guest.locator('strong', { hasText: 'published' }).textContent(), 'published')
    assert.equal(await guest.getByRole('button', { name: 'Edit', exact: true }).count(), 0)
    await guest.waitForFunction(() => {
      const img = document.querySelector('img[src*="style=preview"]')
      return img?.complete && img.naturalWidth > 0
    })
    assert.equal((await guest.request.get(`/template/${slug}/zip?version=1`)).headers()['content-type'], 'application/zip')
    assert.equal((await guest.request.get(`/template/${slug}/preview?version=1`)).headers()['content-type'], 'application/pdf')
    const requiresSignIn = await guest.request.get(await guest.getByRole('link', { name: 'Open as Template' }).getAttribute('href'), {
      maxRedirects: 0,
    })
    assert.equal(requiresSignIn.status(), 303)
    assert.match(requiresSignIn.headers().location, /^\/login\?redir=/)

    await openEditor(reader, fixture.ordinaryProject)
    assert.equal(await reader.locator('meta[name="ol-showTemplatesServerPro"]').getAttribute('content'), null)
    await reader.goto(detailURL)
    const opened = reader.getByRole('link', { name: 'Open as Template' })
    await Promise.all([reader.waitForURL(/\/project\/[0-9a-f]{24}$/), opened.click()])
    assert.ok(!reader.url().endsWith(fixture.source))
    await reader.locator('.cm-content').waitFor()

    await manager.getByRole('button', { name: 'Edit', exact: true }).click()
    await manager.locator('#form-title').fill(fixture.name + ' edited')
    await manager.locator('#submit-edit-template').click()
    await manager.getByRole('heading', { name: fixture.name + ' edited', exact: true }).waitFor()
    await manager.getByRole('button', { name: 'Delete', exact: true }).click()
    await manager.getByRole('dialog').getByRole('button', { name: 'Confirm', exact: true }).click()
    await manager.waitForURL(url => url.href !== detailURL)
    assert.equal((await guest.request.get(`/template/${slug}/preview?version=1`)).status(), 404)
    console.log('Original template manager, public previews, clone, edit and deletion verified')
  } finally {
    await browser.close()
  }
}

run().catch(error => { console.error(error); process.exitCode = 1 })
