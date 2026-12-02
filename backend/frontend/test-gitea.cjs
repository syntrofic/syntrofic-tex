const assert = require('node:assert/strict')
const { setTimeout: delay } = require('node:timers/promises')
const [playwrightDirectory, executablePath, baseURL, projectID, giteaOrigin, repoName] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function run() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({ baseURL, locale: 'en-US', viewport: { width: 1460, height: 950 } })
    await context.addCookies([{
      name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_GITEA_TEST_SESSION, url: baseURL,
    }])
    const page = await context.newPage()
    page.setDefaultTimeout(18000)
    await page.goto('/user/settings')
    const features = await page.request.get('/system/features').then(response => response.json())
    assert.equal(features.giteaSync, true)
    assert.equal(features.gitBridge, false)
    const settings = page.locator('.settings-widget-container').filter({
      has: page.getByRole('heading', { name: 'Gitea', exact: true }),
    })
    const authStart = page.waitForRequest(request => request.url().startsWith(giteaOrigin + '/login/oauth/authorize'))
    await settings.getByRole('link', { name: 'Link', exact: true }).click()
    const redirect = new URL((await authStart).url())
    assert.equal(redirect.searchParams.get('code_challenge_method'), 'S256')
    assert.equal(redirect.searchParams.get('redirect_uri'), baseURL + '/user/gitea-sync/oauth2/callback')
    await page.locator('#user_name').fill(process.env.SYNTROFIC_TEX_TEST_GITEA_USERNAME)
    await page.locator('#password').fill(process.env.SYNTROFIC_TEX_TEST_GITEA_PASSWORD)
    await page.locator('form').filter({ has: page.locator('#user_name') })
      .locator('button.ui.primary.button').click()
    await Promise.all([
      page.waitForURL(/oauth-complete=gitea/),
      page.getByRole('button', { name: /authorize application|authorize/i }).click(),
    ])
    await settings.getByRole('button', { name: 'Unlink', exact: true }).waitFor()
    assert.equal(await page.request.get('/user/gitea-sync/status').then(response => response.json()), true)
    console.log('Gitea OAuth authorization verified on the original settings page')

    await page.goto('/project/' + projectID)
    const source = page.locator('.cm-content')
    await source.waitFor()
    const originalText = await source.innerText()
    await page.getByRole('tab', { name: 'Integrations', exact: true }).click()
    await page.getByRole('button', { name: /^Gitea/ }).click()
    const modal = page.getByRole('dialog')
    await modal.getByLabel(/repository name/i).fill(repoName)
    const [exported] = await Promise.all([
      page.waitForResponse(response => new URL(response.url()).pathname === `/project/${projectID}/gitea-sync/export`),
      modal.getByRole('button', { name: 'Create a Gitea repository', exact: true }).click(),
    ])
    assert.equal(exported.status(), 200)
    const expectedPath = process.env.SYNTROFIC_TEX_TEST_GITEA_USERNAME + '/' + repoName
    const repoLink = modal.getByRole('link', { name: expectedPath, exact: true })
    await repoLink.waitFor()
    assert.equal(await repoLink.getAttribute('href'), giteaOrigin + '/' + expectedPath)
    console.log('Gitea repository exported through the original editor')

    // Gitea marks the repository as nonempty asynchronously after receive-pack.
    let published = false
    for (let attempt = 0; attempt < 40 && !published; attempt++) {
      const listing = await page.request.get('/user/gitea-sync/repos')
      assert.equal(listing.status(), 200)
      const { repos } = await listing.json()
      published = repos.some(repo => repo.fullName === expectedPath)
      if (!published) await delay(200)
    }
    assert.equal(published, true, 'Gitea did not publish the exported repository in its import list')
    await page.goto('/project')
    await page.getByRole('button', { name: 'New project', exact: true }).click()
    await page.getByText('Import from Gitea', { exact: true }).click()
    const row = modal.getByRole('row').filter({ has: page.getByRole('link', { name: expectedPath, exact: true }) })
    const importButton = row.getByRole('button', { name: /import to/i })
    await importButton.waitFor()
    const [response] = await Promise.all([
      page.waitForResponse(response => new URL(response.url()).pathname === '/project/new/gitea-sync'),
      importButton.click(),
    ])
    assert.equal(response.status(), 200)
    await page.waitForURL(url =>
      url.origin === baseURL && /^\/project\/[a-f0-9]{24}$/.test(url.pathname) &&
      url.pathname !== '/project/' + projectID
    )
    await source.waitFor()
    assert.equal(await source.innerText(), originalText)
    console.log('Gitea repository imported from the original project list')
  } finally {
    await browser.close()
  }
}

run().catch(error => {
  console.error(error)
  process.exitCode = 1
})
