const assert = require('node:assert/strict')
const [playwrightDirectory, executablePath, baseURL, projectID] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function run() {
  const browser = await chromium.launch({
    executablePath, headless: true,
    args: ['--host-resolver-rules=MAP * ~NOTFOUND, EXCLUDE 127.0.0.1, EXCLUDE localhost'],
  })
  try {
    const context = await browser.newContext({ baseURL, viewport: { width: 1460, height: 950 } })
    await context.addCookies([{
      name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_DROPBOX_TEST_SESSION, url: baseURL,
    }])
    await context.route('**/*', async route => {
      const location = new URL(route.request().url())
      if (location.origin !== baseURL) return route.abort()
      if (location.pathname !== '/user/dropbox/oauth') return route.continue()

      // Capture the Go redirect before Chromium can follow to the provider.
      const response = await route.fetch({ maxRedirects: 0 })
      assert.equal(response.status(), 303)
      const authorization = new URL(response.headers().location)
      assert.equal(authorization.origin, 'https://www.dropbox.com')
      assert.equal(authorization.pathname, '/oauth2/authorize')
      assert.equal(authorization.searchParams.get('token_access_type'), 'offline')
      assert.equal(authorization.searchParams.get('code_challenge_method'), 'S256')
      assert.ok(authorization.searchParams.get('code_challenge'))
      const callback = new URL(authorization.searchParams.get('redirect_uri'))
      assert.equal(callback.origin, baseURL)
      callback.searchParams.set('state', authorization.searchParams.get('state'))
      callback.searchParams.set('code', 'local-code')
      const redirect = callback.toString().replaceAll('&', '&amp;')
      await route.fulfill({
        contentType: 'text/html; charset=utf-8',
        body: `<meta http-equiv="refresh" content="0; url=${redirect}">`,
      })
    })

    const page = await context.newPage()
    page.setDefaultTimeout(18000)
    await page.goto('/user/settings')
    const features = await page.request.get('/system/features').then(response => response.json())
    assert.equal(features.dropbox, true)
    assert.equal(features.gitBridge, false)
    const settings = page.locator('.settings-widget-container').filter({
      has: page.getByRole('heading', { name: 'Dropbox', exact: true }),
    })
    await Promise.all([
      page.waitForURL(/oauth-complete=dropbox/),
      settings.getByRole('link', { name: 'Link', exact: true }).click(),
    ])
    await page.getByText(/successfully linked your Dropbox account/).waitFor()
    await settings.getByRole('button', { name: 'Unlink', exact: true }).waitFor()
    assert.equal(await page.request.get('/user/dropbox/status').then(response => response.json()), true)
    const invalidCSRF = await page.request.post('/user/dropbox/unlink')
    assert.equal(invalidCSRF.status(), 403)
    await settings.getByTestId('dropbox-sync-status').getByText(/processed all updates/).waitFor()

    const editor = await context.newPage()
    editor.setDefaultTimeout(15000)
    await editor.goto('/project/' + projectID)
    await editor.locator('.cm-content').waitFor()
    await editor.getByRole('tab', { name: 'Integrations', exact: true }).click()
    await editor.getByRole('button', { name: /^Dropbox/ }).click()
    const modal = editor.getByRole('dialog')
    await modal.getByText('Sync with Dropbox', { exact: true }).waitFor()
    const folder = modal.getByRole('link', { name: 'Apps/Fixture Dropbox App/Dropbox browser paper' })
    await folder.waitFor()
    assert.match(await folder.getAttribute('href'), /^https:\/\/www\.dropbox\.com\/home\/Apps\//)
    await modal.getByRole('button', { name: /sync this project now/i }).click()
    await modal.getByText(/has been started in the background/i).waitFor()

    await settings.getByRole('button', { name: 'Unlink', exact: true }).click()
    await page.getByRole('dialog').getByRole('button', { name: 'Unlink', exact: true }).click()
    await settings.getByRole('link', { name: 'Link', exact: true }).waitFor()
    assert.equal(await page.request.get('/user/dropbox/status').then(response => response.json()), false)
    console.log('Original Dropbox account connect, editor sync and revoke verified')
  } finally {
    await browser.close()
  }
}

run().catch(error => {
  console.error(error)
  process.exitCode = 1
})
