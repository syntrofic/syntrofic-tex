const assert = require('node:assert/strict')
const [playwrightDirectory, executablePath, baseURL, projectID] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function run() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({ baseURL, viewport: { width: 1460, height: 950 } })
    await context.addCookies([{ name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_GIT_ACCESS_TEST_SESSION, url: baseURL }])
    const page = await context.newPage()
    page.setDefaultTimeout(12000)
    await page.goto('/user/settings')
    assert.equal(await page.locator('meta[name="ol-gitBridgeEnabled"]').getAttribute('content'), '')
    assert.equal((await page.request.get('/system/features').then(response => response.json())).gitBridge, true)
    const denied = await page.request.post('/oauth/personal-access-tokens')
    assert.equal(denied.status(), 403)

    await page.getByRole('button', { name: 'Generate token', exact: true }).click()
    const modal = page.getByRole('dialog')
    await modal.getByText('Git authentication token', { exact: true }).waitFor()
    const secret = await modal.locator('code').textContent()
    assert.ok(/^olp_[A-Za-z0-9]{36}$/.test(secret), 'new token did not have the upstream format')
    await modal.getByRole('button', { name: 'Close', exact: true }).last().click()
    await modal.waitFor({ state: 'hidden' })
    const tokens = await page.request.get('/oauth/personal-access-tokens').then(response => response.json())
    assert.equal(tokens.length, 1)
    assert.ok(tokens[0].accessTokenPartial === secret.slice(0, 8), 'token partial differs')
    assert.ok(!JSON.stringify(tokens).includes(secret), 'catalog contains full token')
    const options = { headers: { Authorization: 'Bearer ' + secret } }
    const info = await page.request.get('/oauth/token/info', options)
    assert.equal(info.status(), 200)
    const metadata = await info.json()
    assert.equal(metadata.scope, 'git_bridge')
    assert.ok(!JSON.stringify(metadata).includes(secret), 'check echoed a credential')

    const mcpPath = '/project/' + projectID + '/mcp'
    const initialized = await page.request.post(mcpPath, {
      headers: { ...options.headers, Accept: 'application/json, text/event-stream' },
      data: {
        jsonrpc: '2.0', id: 1, method: 'initialize',
        params: { protocolVersion: '2025-11-25', capabilities: {}, clientInfo: { name: 'local-chrome', version: '1' } },
      },
    })
    assert.equal(initialized.status(), 200)
    assert.equal((await initialized.json()).result.serverInfo.name, 'overleaf')

    await page.getByRole('button', { name: 'Add another token', exact: true }).waitFor()
    await page.locator('.linking-git-bridge-revoke-button').click()
    await modal.getByRole('button', { name: 'Delete', exact: true }).click()
    await page.getByRole('button', { name: 'Generate token', exact: true }).waitFor()
    assert.equal((await page.request.get('/oauth/token/info', options)).status(), 401)

    const editor = await context.newPage()
    editor.setDefaultTimeout(12000)
    await editor.goto('/project/' + projectID)
    await editor.locator('.cm-content').waitFor()
    assert.equal(await editor.locator('meta[name="ol-gitBridgeEnabled"]').getAttribute('content'), '')
    await editor.getByRole('tab', { name: 'Integrations', exact: true }).click()
    await editor.getByRole('button', { name: /^Git integration/ }).click()
    const gitModal = editor.getByRole('dialog')
    await gitModal.getByText('Clone with Git', { exact: true }).waitFor()
    const command = await gitModal.locator('code').textContent()
    assert.ok(command.startsWith('git clone ') && command.endsWith('/git/' + projectID))
    await editor.keyboard.press('Escape')
    await gitModal.waitFor({ state: 'hidden' })
    await editor.getByRole('button', { name: /^MCP server/i }).click()
    const mcpModal = editor.getByRole('dialog')
    await mcpModal.getByRole('tab', { name: 'Codex' }).click()
    assert.ok((await mcpModal.textContent()).includes(baseURL + mcpPath))
    console.log('Original Git tokens, clone dialog, and MCP connection dialog verified')
  } finally {
    await browser.close()
  }
}

run().catch(error => {
  console.error(error)
  process.exitCode = 1
})
