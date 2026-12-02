const assert = require('node:assert/strict')

const [playwright, executablePath, baseURL, project] = process.argv.slice(2)
const { chromium } = require(playwright)
const settings = baseURL + '/user/settings'
const editor = baseURL + '/project/' + project

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({
      locale: 'en-US',
      viewport: { width: 1440, height: 1000 },
    })
    await context.addCookies([{
      name: 'syntrofic_tex_session',
      value: process.env.SYNTROFIC_TEX_REFERENCE_BROWSER_SESSION,
      url: baseURL,
      httpOnly: true,
      sameSite: 'Lax',
    }])
    await context.route(url => ['/user/zotero/oauth', '/user/mendeley/oauth'].includes(url.pathname) &&
      url.origin === baseURL, async route => {
      const response = await route.fetch({ maxRedirects: 0 })
      assert.equal(response.status(), 302)
      const target = new URL(response.headers().location, baseURL)
      const body = new URLSearchParams()
      let provider
      if (target.hostname === 'www.zotero.org' && target.pathname === '/oauth/authorize') {
        assert.equal(target.searchParams.get('library_access'), '1')
        assert.equal(target.searchParams.get('all_groups'), 'read')
        provider = 'zotero'
        body.set('oauth_token', target.searchParams.get('oauth_token'))
        body.set('oauth_verifier', 'fixture-verifier')
      } else if (target.hostname === 'api.mendeley.com' && target.pathname === '/oauth/authorize') {
        assert.equal(target.searchParams.get('scope'), 'all')
        provider = 'mendeley'
        body.set('state', target.searchParams.get('state'))
        body.set('code', 'fixture-code')
      } else {
        throw new Error('Unexpected local authorization redirect: ' + target.origin + target.pathname)
      }
      await route.fulfill({
        status: 302,
        headers: { Location: baseURL + '/user/' + provider + '/oauth/callback?' + body },
      })
    })
    const page = await context.newPage()
    page.setDefaultTimeout(15000)
    const errors = []
    page.on('pageerror', error => errors.push(error.stack))

    await page.goto(settings + '#references')
    const widget = name => page.locator('.settings-widget-container').filter({
      has: page.getByRole('heading', { name, exact: true }),
    })
    for (const name of ['Zotero', 'Mendeley']) {
      await widget(name).getByRole('button', { name: 'Link to ' + name }).click()
      await widget(name).getByRole('button', { name: 'Unlink', exact: true }).waitFor()
    }

    await page.goto(editor)
    const tree = page.getByTestId('file-tree-inner')
    for (const [name, file, group] of [
      ['Zotero', 'zotero.bib', 'Zotero fixture group'],
      ['Mendeley', 'mendeley.bib', 'Mendeley fixture group'],
    ]) {
      await page.getByRole('button', { name: 'New file', exact: true }).click()
      const dialog = page.getByRole('dialog')
      const mode = dialog.getByRole('button', { name: 'From ' + name, exact: true })
      await mode.waitFor().catch(async error => {
        const buttons = await dialog.getByRole('button').allTextContents()
        const user = await page.locator('meta[name=ol-user]').getAttribute('content')
        throw new Error(`${error.message}\nDialog buttons: ${buttons.join(', ')}\nProvider flags: ${JSON.stringify(JSON.parse(user).refProviders)}`)
      })
      await mode.click()
      await dialog.getByLabel('Library', { exact: true }).selectOption({ label: group })
      const [created] = await Promise.all([
        page.waitForResponse(response => response.url() === editor + '/linked_file' && response.request().method() === 'POST'),
        dialog.getByRole('button', { name: 'Create', exact: true }).click(),
      ])
      assert.equal(created.status(), 200)
      await tree.getByText(file, { exact: true }).click()
      const refresh = page.getByRole('button', { name: 'Refresh', exact: true })
      await refresh.waitFor()
      const [replaced] = await Promise.all([
        page.waitForResponse(response => response.url().startsWith(editor + '/linked_file/') &&
          response.url().endsWith('/refresh') && response.request().method() === 'POST'),
        refresh.click(),
      ])
      assert.equal(replaced.status(), 200)
      assert.notEqual((await replaced.json()).new_file_id, (await created.json()).new_file_id)
    }

    await page.goto(settings + '#references')
    for (const name of ['Zotero', 'Mendeley']) {
      await widget(name).getByRole('button', { name: 'Unlink', exact: true }).click()
      await page.getByRole('dialog').getByRole('button', { name: 'Unlink', exact: true }).click()
      await widget(name).getByRole('button', { name: 'Link to ' + name }).waitFor()
    }
    assert.deepEqual(errors, [])
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
