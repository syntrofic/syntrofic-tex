const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL, projectID, word] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)
const projectURL = baseURL + '/project/' + projectID
const settingsURL = baseURL + '/user/settings'

async function authenticatedPage(browser, session) {
  const context = await browser.newContext({
    viewport: { width: 1440, height: 1000 },
    locale: 'en-US',
    colorScheme: 'light',
  })
  await context.addCookies([{
    name: 'syntrofic_tex_session',
    value: session,
    url: baseURL,
    httpOnly: true,
    sameSite: 'Lax',
  }])
  const page = await context.newPage()
  page.setDefaultTimeout(12000)
  return page
}

async function metaJSON(page, name) {
  return JSON.parse(await page.locator('meta[name="ol-' + name + '"]').getAttribute('content'))
}

async function openEditorSettings(page, tab) {
  await page.locator('.ide-rail').getByRole('button', { name: 'Settings', exact: true }).click()
  await page.locator('#ide-settings-tabs-tab-' + tab).click()
}

async function changeUserPreference(page, name, action) {
  const [response] = await Promise.all([
    page.waitForResponse(response =>
      response.url() === settingsURL &&
      response.request().method() === 'POST' &&
      Object.hasOwn(response.request().postDataJSON(), name)
    ),
    action(),
  ])
  assert.equal(response.status(), 200)
}

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const owner = await authenticatedPage(browser, process.env.SYNTROFIC_TEX_PREFERENCES_BROWSER_OWNER)
    const second = await authenticatedPage(browser, process.env.SYNTROFIC_TEX_PREFERENCES_BROWSER_SECOND)
    const other = await authenticatedPage(browser, process.env.SYNTROFIC_TEX_PREFERENCES_BROWSER_OTHER)
    const errors = []
    for (const page of [owner, second, other]) {
      page.on('pageerror', error => errors.push(error.stack))
    }

    await owner.goto(projectURL)
    await owner.locator('.cm-content').waitFor()
    const original = await metaJSON(owner, 'userSettings')
    assert.equal(original.fontSize, 18)
    assert.equal(original.overallTheme, '')
    assert.deepEqual(await metaJSON(owner, 'learnedWords'), [word])

    await openEditorSettings(owner, 'appearance')
    await changeUserPreference(owner, 'fontSize', () => owner.locator('#fontSize').selectOption('22'))
    await changeUserPreference(owner, 'overallTheme', () => owner.locator('#overallTheme').selectOption('light-'))
    await owner.locator('#ide-settings-tabs-tab-spelling_and_language').click()
    await owner.locator('#dictionary-settings').click()
    const dictionaryWord = owner.locator('.dictionary-entry').filter({ hasText: word })
    await dictionaryWord.waitFor()
    const removed = owner.waitForResponse(response => response.url() === baseURL + '/spelling/unlearn')
    await dictionaryWord.locator('button').click()
    assert.equal((await removed).status(), 204)

    await second.goto(projectURL)
    assert.equal((await metaJSON(second, 'userSettings')).fontSize, 22)
    assert.equal((await metaJSON(second, 'userSettings')).overallTheme, 'light-')
    assert.deepEqual(await metaJSON(second, 'learnedWords'), [])

    await owner.goto(settingsURL)
    await owner.getByRole('heading', { name: 'Account Settings', exact: false }).waitFor()
    assert.equal(await owner.locator('#first-name-input').getAttribute('readonly'), '')
    assert.equal(await owner.locator('#first-name-input').inputValue(), 'Preferences')
    assert.equal(await owner.locator('#email-input').getAttribute('readonly'), '')
    await owner.getByText('Password settings are managed externally.').waitFor()
    await owner.getByRole('link', { name: 'Manage sessions' }).click()
    await owner.getByRole('heading', { name: 'Your Sessions' }).waitFor()
    const clearing = owner.waitForResponse(response =>
      response.url() === baseURL + '/user/sessions/clear' && response.request().method() === 'POST'
    )
    await owner.getByRole('button', { name: 'Clear sessions' }).click()
    assert.equal((await clearing).status(), 201)
    const revoked = await second.request.get(baseURL + '/project', { maxRedirects: 0 })
    assert.equal(revoked.status(), 303)
    assert.match(revoked.headers().location, /^\/login\?/)

    // The server-rendered sessions page uses the original non-React menu.
    await owner.locator('#language-picker-toggle').click()
    const [formLocale] = await Promise.all([
      owner.waitForResponse(response => response.url() === settingsURL + '/locale'),
      owner.getByRole('menuitem', { name: 'Deutsch', exact: true }).click(),
    ])
    assert.equal(formLocale.status(), 303)
    await owner.waitForFunction(() => document.documentElement.lang === 'de')

    await owner.goto(settingsURL)
    await owner.locator('#language-picker-toggle').click()
    try {
      await changeUserPreference(owner, 'locale', () =>
        owner.getByRole('menuitem', { name: '简体中文', exact: true }).click({ timeout: 8000 })
      )
    } catch (error) {
      const languageMenu = await owner.locator('.dropdown-menu[aria-labelledby="language-picker-toggle"]')
        .textContent({ timeout: 1000 }).catch(() => '')
      throw new Error(error.message + '\nLanguage menu: ' + languageMenu + '\n' + errors.join('\n'))
    }
    await owner.waitForFunction(() => document.documentElement.lang === 'zh-CN')
    await owner.getByRole('heading', { name: '账户设置', exact: false }).waitFor()

    await owner.goto(baseURL + '/project')
    assert.equal((await metaJSON(owner, 'i18n')).currentLangCode, 'zh-CN')
    assert.equal((await metaJSON(owner, 'userSettings')).overallTheme, 'light-')
    await owner.goto(projectURL)
    assert.equal((await metaJSON(owner, 'i18n')).currentLangCode, 'zh-CN')
    await other.goto(baseURL + '/project')
    assert.equal((await metaJSON(other, 'i18n')).currentLangCode, 'en')
    assert.equal((await metaJSON(other, 'userSettings')).overallTheme, 'system')
    assert.deepEqual(errors, [])
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
