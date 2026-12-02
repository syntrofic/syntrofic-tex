const assert = require('node:assert/strict')

const [
  playwrightDirectory,
  executablePath,
  baseURL,
  expectedName = 'Local Spectral Methods',
  expectedID = '6a0000000000000000000002',
] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const page = await browser.newPage({
      viewport: { width: 1400, height: 900 },
      colorScheme: 'light',
      locale: 'en-US',
    })
    const session = process.env.SYNTROFIC_TEX_BROWSER_TEST_SESSION
    if (session) {
      await page.context().addCookies([{
        name: 'syntrofic_tex_session', value: session, url: baseURL,
        httpOnly: true, sameSite: 'Lax',
      }])
    }
    const errors = []
    page.on('pageerror', error => errors.push(error.message))
    page.on('response', response => {
      if (response.url().startsWith(baseURL) && response.status() >= 400) {
        errors.push(response.status() + ' ' + response.url())
      }
    })
    await page.goto(baseURL + '/project')
    await page.getByRole('heading', { name: 'All projects', exact: false }).waitFor({ timeout: 20000 })
    const project = page.getByRole('link', { name: expectedName })
    await project.waitFor({ timeout: 10000 })
    assert.equal(await project.getAttribute('href'), '/project/' + expectedID)
    assert.equal(await page.locator('#main-stylesheet').evaluate(link => Boolean(link.sheet)), true)
    await page.waitForFunction(() =>
      document.body.dataset.theme === 'light' && !document.body.dataset.initialTheme)
    await page.emulateMedia({ colorScheme: 'dark' })
    await page.waitForFunction(() => document.body.dataset.theme === 'default')
    assert.deepEqual(errors, [])
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
