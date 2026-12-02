const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({
      viewport: { width: 1400, height: 900 },
      colorScheme: 'light',
      locale: 'en-US',
      acceptDownloads: true,
    })
    await context.addCookies([{
      name: 'syntrofic_tex_session',
      value: process.env.SYNTROFIC_TEX_BROWSER_TEST_SESSION,
      url: baseURL,
      httpOnly: true,
      sameSite: 'Lax',
    }])
    const page = await context.newPage()
    await page.goto(baseURL + '/project')
    const settings = JSON.parse(await page.getAttribute('meta[name="ol-ExposedSettings"]', 'content'))
    assert.equal(settings.enablePandocConversions, true)
    const projectButton = page.locator('.new-project-dropdown')
    await projectButton.getByRole('button', { name: 'New project', exact: true }).click()
    await projectButton.getByText('Markdown document', { exact: true }).click()
    const upload = page.locator('#upload-project-modal input[type="file"]:not([webkitdirectory])')
    const [response] = await Promise.all([
      page.waitForResponse(reply => new URL(reply.url()).pathname === '/project/new/import-document'),
      upload.setInputFiles({
        name: 'Original UI conversion.md',
        mimeType: 'text/markdown',
        buffer: Buffer.from('# From the existing menu\n\nOriginal browser conversion body.\n'),
      }),
    ])
    assert.equal(response.status(), 200)
    await page.waitForURL(/\/project\/[a-f0-9]+(?:\?.*)?$/)
    await page.locator('#converted-from-document-modal').getByRole('button', { name: 'Start editing', exact: true }).click()
    await page.locator('.cm-content').getByText('Original browser conversion body.', { exact: true }).waitFor()

    await page.getByRole('button', { name: 'Project title options', exact: true }).click()
    const [download] = await Promise.all([
      page.waitForEvent('download', { timeout: 45000 }),
      page.getByText('Export as Word document (.docx)', { exact: true }).click(),
    ])
    assert.match(download.suggestedFilename(), /\.docx$/)
    assert.equal(await download.failure(), null)
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
