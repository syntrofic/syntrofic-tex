const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL, projectID] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({ baseURL, locale: 'en-US' })
    await context.addCookies([{
      name: 'syntrofic_tex_session',
      value: process.env.SYNTROFIC_TEX_SITE_CONTROLS_TEST_SESSION,
      url: baseURL, httpOnly: true, sameSite: 'Lax',
    }])
    const page = await context.newPage()
    await page.goto('/admin')
    await page.getByRole('heading', { name: 'Admin Panel', exact: true }).waitFor()

    await page.getByRole('tab', { name: 'Open Sockets', exact: true }).click()
    const sockets = page.locator('#open-sockets')
    await sockets.getByText(/^Inbound HTTP sockets - total : [1-9]\d*/).waitFor()
    await sockets.getByText('Editor WebSockets - total : 1', { exact: true }).waitFor()
    await sockets.getByText(/^Outbound Casdoor HTTP sockets - total : [1-9]\d*$/).waitFor()
    const details = await sockets.innerText()
    assert.match(details, /Opening : \d+.*Active : \d+.*Idle : \d+/s)
    assert.doesNotMatch(details, /127\.0\.0\.1|\.well-known|\/project\//)
    assert.ok(!details.includes(projectID))
    await page.getByRole('tab', { name: 'System Messages', exact: true }).click()

    async function submit(label, route) {
      const result = page.waitForResponse(response =>
        response.request().method() === 'POST' && new URL(response.url()).pathname === route
      )
      await page.getByRole('button', { name: label, exact: true }).click()
      assert.equal((await result).status(), 302)
    }

    const announcement = '<strong>Local maintenance 文档</strong>'
    await page.getByLabel('Message', { exact: true }).fill(announcement)
    await submit('Post Message', '/admin/messages')
    assert.equal(await page.locator('li.system-message').textContent(), announcement)
    assert.equal(await page.locator('li.system-message strong').count(), 0)
    const dashboard = await context.newPage()
    await dashboard.bringToFront()
    const banner = dashboard.waitForResponse(response => response.url().endsWith('/system/messages'))
    await dashboard.goto('/project')
    assert.equal((await banner).status(), 200)
    await dashboard.locator('li.system-message').filter({ hasText: announcement }).first().waitFor()
    await dashboard.close()
    await submit('Clear all messages', '/admin/messages/clear')
    await page.locator('li.system-message').waitFor({ state: 'detached' })

    const editorTab = page.getByRole('tab', { name: 'Open/Close Editor', exact: true })
    await editorTab.click()
    await submit('Close Editor', '/admin/closeEditor')
    await page.waitForURL('**/admin#open-close-editor')
    const closedEditor = await context.newPage()
    assert.equal((await closedEditor.goto('/project/' + projectID)).status(), 503)
    await closedEditor.getByRole('heading', { name: 'Maintenance', exact: true }).waitFor()
    await closedEditor.close()

    await submit('Disconnect all users', '/admin/disconnectAllUsers')
    await submit('Reopen Editor', '/admin/openEditor')
    assert.equal((await page.goto('/project')).status(), 200)
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
