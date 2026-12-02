const assert = require('node:assert/strict')
const [playwrightDirectory, executablePath, baseURL, projectID] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({
      baseURL, viewport: { width: 1500, height: 1000 }, locale: 'en-US',
    })
    await context.addCookies([{
      name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_WORKBENCH_TEST_SESSION,
      url: baseURL, httpOnly: true, sameSite: 'Lax',
    }])
    const page = await context.newPage()
    await page.goto('/project/' + projectID)
    const exposed = JSON.parse(await page.locator('meta[name="ol-ExposedSettings"]').getAttribute('content'))
    assert.equal(exposed.aiAvailable, true)
    await page.getByRole('tab', { name: /AI assistant/i }).click()
    const composer = page.locator('textarea:visible').first()
    const consent = page.getByRole('button', { name: /accept and continue/i })
    await Promise.race([composer.waitFor(), consent.waitFor()])
    if (await consent.isVisible()) {
      const [recorded] = await Promise.all([
        page.waitForResponse(response => response.url().endsWith('/tutorial/workbench-consent-release/complete')),
        consent.click(),
      ])
      assert.equal(recorded.status(), 204)
    }
    await composer.fill('Give me a project greeting.')
    const [reply] = await Promise.all([
      page.waitForResponse(response => response.url().endsWith('/workbench/chat')),
      page.getByRole('button', { name: 'Send', exact: true }).click(),
    ])
    assert.equal(reply.status(), 200)
    await page.getByText('Local model answer.', { exact: true }).first().waitFor()
    await page.reload()
    const tutorials = JSON.parse(await page.locator('meta[name="ol-inactiveTutorials"]').getAttribute('content'))
    assert.ok(tutorials.includes('workbench-consent-release'))

  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
