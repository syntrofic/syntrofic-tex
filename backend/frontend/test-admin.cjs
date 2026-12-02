const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL, userID, projectID, projectName] = process.argv.slice(2)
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
    await page.locator('#admin-user-root').getByText('Local project customer', { exact: false }).first().waitFor()
    const projectsLoaded = page.waitForResponse(response => response.url().includes('/admin/projects/list'))
    await page.goto('/admin/project')
    assert.equal((await projectsLoaded).status(), 200)
    await page.locator('#admin-projects-root').getByRole('link', { name: projectName, exact: true }).click()
    await page.waitForURL('**/admin/project/' + projectID)
    await page.locator('#admin-project-root').getByText(projectName, { exact: true }).first().waitFor()
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
