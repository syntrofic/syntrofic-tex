const assert = require('node:assert/strict')

const [playwright, executablePath, baseURL, json] = process.argv.slice(2)
const { chromium, request } = require(playwright)
const fixture = JSON.parse(json)

async function openGuest(browser, link, project) {
  const context = await browser.newContext({ locale: 'en-US' })
  const page = await context.newPage()
  const revoked = new Promise(resolve => {
    page.on('websocket', socket => {
      socket.on('framereceived', frame => {
        if (String(frame.payload).includes('project:access:revoked')) resolve()
      })
    })
  })
  await page.goto(baseURL + link)
  await page.waitForURL(baseURL + project)
  await page.locator('.cm-content').getByText('\\section{Introduction}', { exact: true }).waitFor()
  assert.equal(await page.locator('meta[name="ol-anonymous"]').getAttribute('content'), '')
  assert.equal(await page.locator('meta[name="ol-isRestrictedTokenMember"]').getAttribute('content'), '')
  assert.ok(!(await context.cookies()).some(cookie => cookie.name === 'syntrofic_tex_session'))
  const cookies = await context.cookies()
  assert.ok(cookies.some(cookie => cookie.name.startsWith('syntrofic_tex_guest_') && cookie.httpOnly))
  return { page, context, revoked }
}

async function waitRevoked(promise, scenario) {
  let timer
  try {
    await Promise.race([promise, new Promise((_, reject) => {
      timer = setTimeout(() => reject(new Error(`Active ${scenario} guest socket did not receive revocation`)), 8000)
    })])
  } finally {
    clearTimeout(timer)
  }
}

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  const owner = await request.newContext({
    baseURL,
    extraHTTPHeaders: {
      Cookie: `syntrofic_tex_session=${process.env.SYNTROFIC_TEX_BROWSER_TEST_SESSION}`,
      'X-CSRF-Token': process.env.SYNTROFIC_TEX_BROWSER_TEST_CSRF,
    },
  })
  try {
    const viewer = await openGuest(browser, fixture.modernLink, fixture.modernProject)
    const csrf = await viewer.page.locator('meta[name="ol-csrfToken"]').getAttribute('content')
    const file = await viewer.page.request.get(baseURL + fixture.modernDoc)
    assert.equal(file.status(), 200)
    assert.equal((await viewer.page.request.get(baseURL + fixture.legacyDoc)).status(), 401)
    assert.equal((await viewer.page.request.get(baseURL + fixture.modernProject + '/latest/history')).status(), 401)
    assert.equal((await viewer.page.request.post(baseURL + fixture.modernProject + '/doc', {
      headers: { 'X-CSRF-Token': csrf }, data: { name: 'write-denied.tex' },
    })).status(), 403)
    await viewer.page.waitForResponse(response =>
      new URL(response.url()).pathname === fixture.modernProject + '/compile' && response.ok(), { timeout: 500 }).catch(() => {})
    let compiled
    for (let attempt = 0; attempt < 3; attempt++) {
      const response = await viewer.page.request.post(baseURL + fixture.modernProject + '/compile', {
        headers: { 'X-CSRF-Token': csrf }, data: { stopOnFirstError: true },
      })
      assert.equal(response.status(), 200)
      compiled = await response.json()
      if (compiled.status !== 'too-recently-compiled') break
      await new Promise(resolve => setTimeout(resolve, 500))
    }
    assert.equal(compiled.status, 'success')
    const pdf = compiled.outputFiles.find(file => file.path === 'output.pdf')
    assert.ok(pdf)
    assert.equal((await viewer.page.request.get(new URL(pdf.url, baseURL).href)).status(), 200)

    assert.equal((await owner.post(fixture.modernProject + '/sharing-link', { data: { privileges: false } })).status(), 200)
    await waitRevoked(viewer.revoked, 'modern viewer')
    assert.equal((await viewer.page.request.get(baseURL + fixture.modernDoc)).status(), 401)
    assert.equal((await viewer.page.request.get(new URL(pdf.url, baseURL).href)).status(), 401)
    await viewer.context.close()

    const legacyReader = await openGuest(browser, fixture.legacyReadLink, fixture.legacyProject)
    assert.equal((await legacyReader.page.request.get(baseURL + fixture.legacyDoc)).status(), 200)
    const writer = await openGuest(browser, fixture.legacyEditLink, fixture.legacyProject)
    await writer.page.locator('.cm-content .cm-line').last().click()
    await writer.page.keyboard.press('End')
    await writer.page.keyboard.press('Enter')
    await writer.page.keyboard.insertText('% 匿名编辑保留到项目')
    await legacyReader.page.locator('.cm-content').getByText('% 匿名编辑保留到项目', { exact: true }).waitFor()
    const saved = await owner.get(fixture.legacyDoc)
    assert.ok((await saved.text()).includes('% 匿名编辑保留到项目'))
    assert.equal((await owner.post(fixture.legacyProject + '/settings/admin', { data: { publicAccessLevel: 'private' } })).status(), 204)
    await Promise.all([waitRevoked(legacyReader.revoked, 'legacy viewer'), waitRevoked(writer.revoked, 'legacy editor')])
    assert.equal((await writer.page.request.get(baseURL + fixture.legacyDoc)).status(), 401)
  } finally {
    await owner.dispose()
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
