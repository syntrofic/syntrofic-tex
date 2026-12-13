const assert = require('node:assert/strict')

const [playwright, executablePath, baseURL, json] = process.argv.slice(2)
const { chromium } = require(playwright)
const fixture = JSON.parse(json)

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({ locale: 'en-US' })
    const page = await context.newPage()
    const pageErrors = []
    page.on('pageerror', error => pageErrors.push(error.message))

    const privateShare = fixture.privateShare || fixture.share
    await page.goto(baseURL + privateShare)
    await page.waitForURL(url => url.pathname === '/login')
    assert.equal(new URL(page.url()).searchParams.get('redir'), privateShare)

    await context.addCookies([{ name: 'local-invite-user', value: fixture.recipient, url: baseURL }])
    const invalid = await page.goto(baseURL + fixture.invalid)
    assert.equal(invalid.status(), 404)
    await page.locator('#project-invite-not-valid-page h1').waitFor()

    await page.goto(baseURL + fixture.invite)
    await page.locator('#project-invite-page h1').getByText(fixture.projectName, { exact: false }).waitFor()
    assert.equal(await page.locator('meta[name="ol-project_id"]').getAttribute('content'), fixture.project)
    await page.getByRole('button', { name: /^join project$/i }).click()
    await page.waitForURL(baseURL + '/project/' + fixture.project)

    await context.addCookies([{ name: 'local-invite-user', value: fixture.viewer, url: baseURL }])
    await page.goto(baseURL + fixture.share)
    await page.locator('#project-invite-page h1').getByText(fixture.projectName, { exact: false }).waitFor()
    await page.getByRole('button', { name: /^join project$/i }).click()
    await page.waitForURL(baseURL + '/project/' + fixture.project)

    const legacyProject = fixture.legacyProject || fixture.project
    await context.addCookies([{ name: 'local-invite-user', value: fixture.legacyUser, url: baseURL }])
    for (const link of [fixture.legacyReader, fixture.legacyEditor]) {
      await page.goto(baseURL + link)
      await page.locator('#token-access-page h1').getByText(fixture.projectName, { exact: false }).waitFor()
      await page.getByRole('button', { name: /^join project$/i }).click()
      await page.waitForURL(baseURL + '/project/' + legacyProject)
    }
    assert.deepEqual(pageErrors, [])
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
