const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, origin, external] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({ baseURL: origin, locale: 'en-US', viewport: { width: 1440, height: 900 } })
    await context.route('**/*', route => {
      const target = new URL(route.request().url()).origin
      return target === origin || target === external ? route.continue() : route.abort()
    })
    const publicPage = await context.newPage()
    await publicPage.goto('/devs')
    await publicPage.getByRole('heading', { name: 'Overleaf API', exact: true }).waitFor()
    await publicPage.getByRole('menuitem', { name: 'Sign in or Sign up', exact: true }).waitFor()
    const goToCompiler = page => page.waitForURL(/\/project\/[0-9a-f]{24}$/)
    const seeSource = (page, text) => page.locator('.cm-content').getByText(text, { exact: false }).first().waitFor()

    await context.addCookies([{
      name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_OPEN_IN_BROWSER_SESSION, url: origin, httpOnly: true,
    }])
    const devs = await context.newPage()
    await devs.goto('/devs')
    await devs.getByRole('heading', { name: 'Overleaf API', exact: true }).waitFor()
    const archive = devs.getByRole('link', { name: 'A zipped project', exact: true })
    assert.equal(new URL(await archive.getAttribute('href')).origin, origin)
    await archive.click()
    await goToCompiler(devs)
    await seeSource(devs, 'documentclass')
    await devs.goto('/devs')
    const [snippet] = await Promise.all([
      devs.waitForEvent('popup'),
      devs.locator('a[data-open-in-overleaf]').first().click(),
    ])
    await goToCompiler(snippet)
    await seeSource(snippet, 'renewcommand')

    const foreign = await context.newPage()
    await foreign.goto(external)
    await foreign.getByRole('button', { name: 'Import from another site', exact: true }).click()
    await foreign.waitForURL(/\/docs\?resume=/)
    await foreign.getByText('Create a new project using the files submitted from another site?', { exact: true }).waitFor()
    const [confirmation] = await Promise.all([
      foreign.waitForResponse(response => response.request().method() === 'POST' && new URL(response.url()).pathname === '/docs'),
      foreign.getByRole('button', { name: 'Open in Overleaf', exact: true }).click(),
    ])
    const confirmationHeaders = await confirmation.request().allHeaders()
    assert.equal(confirmation.status(), 303,
      `confirmation failed for ${confirmationHeaders.origin} (${confirmationHeaders['sec-fetch-site']})`)
    await goToCompiler(foreign)
    await seeSource(foreign, 'Safe cross-origin browser example')
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
