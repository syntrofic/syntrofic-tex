const assert = require('node:assert/strict')
const [playwrightDirectory, executablePath, baseURL, projectID, alternate, full] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({ baseURL, locale: 'en-US', viewport: { width: 1400, height: 900 } })
    await context.addCookies([{
      name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_COMPILE_TEST_SESSION, url: baseURL,
    }])
    const page = await context.newPage()
    page.setDefaultTimeout(15000)
    const projectPath = '/project/' + projectID
    const openSettings = async () => {
      await page.locator('.ide-rail').getByRole('button', { name: 'Settings', exact: true }).click()
      await page.locator('#ide-settings-tabs-tab-compiler').click()
    }
    const updateSetting = async (name, value, action) => {
      const [response] = await Promise.all([
        page.waitForResponse(response => response.url() === baseURL + projectPath + '/settings' &&
          response.request().method() === 'POST' && response.request().postDataJSON()?.[name] === value),
        action(),
      ])
      assert.equal(response.status(), 204)
    }
    await page.goto(projectPath)
    await page.locator('.cm-content').waitFor()
    await openSettings()
    const images = page.locator('#imageName')
    const png = page.locator('#optimizeCompiles')
    assert.equal(await images.inputValue(), alternate)
    assert.equal(await images.locator('option:checked').innerText(), 'TeX Live Basic 2026')
    assert.equal(await png.isChecked(), false)
    await updateSetting('imageName', full, () => images.selectOption(full))
    await updateSetting('png2pdf', true, () => png.click())
    await page.reload()
    await page.locator('.cm-content').waitFor()
    await openSettings()
    assert.equal(await images.inputValue(), full)
    assert.equal(await images.locator('option:checked').innerText(), 'TeX Live 2026')
    assert.equal(await png.isChecked(), true)
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
