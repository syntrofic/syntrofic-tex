const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL, destination, source] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function run() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({ baseURL, viewport: { width: 1440, height: 900 } })
    await context.addCookies([{
      name: 'syntrofic_tex_session', value: process.env.SYNTROFIC_TEX_LINKED_BROWSER_SESSION, url: baseURL,
    }])
    const page = await context.newPage()
    page.setDefaultTimeout(15000)
    await page.goto('/project/' + destination)
    await page.locator('.cm-content').waitFor()
    const flags = JSON.parse(await page.locator('meta[name="ol-ExposedSettings"]').getAttribute('content'))
    assert.equal(flags.hasLinkUrlFeature, true)
    assert.equal(flags.hasLinkedProjectFileFeature, true)
    assert.equal(flags.hasLinkedProjectOutputFileFeature, true)

    async function chooseMode(name) {
      await page.getByRole('button', { name: 'New file', exact: true }).click()
      const dialog = page.getByRole('dialog')
      const mode = dialog.getByRole('button', { name: new RegExp(name, 'i') })
      await mode.click().catch(async error => {
        throw new Error(`${error.message}\nDialog buttons: ${(await dialog.getByRole('button').allTextContents()).join(', ')}`)
      })
      return dialog
    }

    async function create(dialog, name, expectedContents) {
      const response = page.waitForResponse(result => result.url().endsWith('/linked_file'))
      await dialog.getByRole('button', { name: 'Create', exact: true }).click()
      const reply = await response
      assert.equal(reply.status(), 200)
      const { new_file_id: file } = await reply.json()
      await dialog.waitFor({ state: 'hidden' })
      await page.getByText(name, { exact: true }).first().waitFor()
      const downloaded = await page.request.get(`/project/${destination}/file/${file}`)
      assert.equal(downloaded.status(), 200)
      assert.ok((await downloaded.text()).startsWith(expectedContents))
    }

    const remote = await chooseMode('From external URL')
    await remote.locator('#import-from-url').fill('http://fixture.example/linked.csv')
    await remote.getByLabel('File Name In This Project').fill('browser.csv')
    await create(remote, 'browser.csv', 'URL refreshed by another project editor')

    const entity = await chooseMode('From another project')
    await entity.locator('#project-select').selectOption(source)
    await entity.getByLabel('Select a File').selectOption('/main.tex')
    await entity.getByLabel('File Name In This Project').fill('browser-source.tex')
    await create(entity, 'browser-source.tex', 'Refreshed source')

    const output = await chooseMode('From another project')
    await output.locator('#project-select').selectOption(source)
    await output.getByRole('button', { name: 'select from output files' }).click()
    await output.getByLabel('Select an Output File').selectOption('output.pdf')
    await create(output, 'Linked file source.pdf', '%PDF-')
  } finally {
    await browser.close()
  }
}

run().catch(error => {
  console.error(error)
  process.exitCode = 1
})
