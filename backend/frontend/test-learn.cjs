const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function run() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const page = await browser.newPage({ baseURL, viewport: { width: 1440, height: 900 } })
    page.setDefaultTimeout(10000)
    assert.equal((await page.goto('/learn')).status(), 200)
    await page.getByRole('heading', { name: 'Main Page' }).waitFor()
    await page.getByRole('menuitem', { name: 'Documentation', exact: true }).first().waitFor()
    await page.locator('.wiki .contents').getByRole('link', { name: 'Working with figures' }).click()
    await page.waitForURL('**/learn/latex/LaTeX_Figures')
    await page.getByRole('heading', { name: 'LaTeX Figures' }).waitFor()
    await page.getByText('Figures fixture.').waitFor()
    assert.equal(await page.locator('script').filter({ hasText: 'unexpectedActiveContent' }).count(), 0)
    const settings = JSON.parse(await page.locator('meta[name="ol-ExposedSettings"]').getAttribute('content'))
    assert.equal(settings.wikiEnabled, true)
  } finally {
    await browser.close()
  }
}

run().catch(error => {
  console.error(error)
  process.exitCode = 1
})
