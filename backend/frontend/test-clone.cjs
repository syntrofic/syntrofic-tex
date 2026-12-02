const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL, name] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({
      baseURL, viewport: { width: 1440, height: 900 }, locale: 'en-US',
    })
    await context.addCookies([{
      name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_CLONE_TEST_SESSION,
      url: baseURL, httpOnly: true, sameSite: 'Lax',
    }])
    const page = await context.newPage()
    await page.goto('/project')
    const original = page.getByRole('row').filter({ has: page.getByRole('link', { name, exact: true }) })
    await original.getByRole('button', { name: 'Copy', exact: true }).click()
    const copy = page.locator('#clone-project-modal')
    await copy.getByText('Local tag', { exact: true }).waitFor()
    const copiedName = 'Copied 原版 fixture'
    await copy.getByRole('textbox', { name: 'New name' }).fill(copiedName)
    const [response] = await Promise.all([
      page.waitForResponse(response => response.request().method() === 'POST' && response.url().endsWith('/clone')),
      copy.getByRole('button', { name: 'Copy', exact: true }).click(),
    ])
    assert.equal(response.status(), 200)
    const project = await response.json()
    const copiedLink = page.getByRole('link', { name: copiedName, exact: true })
    await copiedLink.waitFor()
    assert.equal(new URL(await copiedLink.getAttribute('href'), baseURL).pathname, '/project/' + project.project_id)
    await page.reload()
    await copiedLink.waitFor()
    await page.goto('/project/' + project.project_id)
    await page.locator('.cm-content').getByText('Introduction', { exact: false }).first().waitFor()
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
