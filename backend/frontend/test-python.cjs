const assert = require('node:assert/strict')

const [playwrightDirectory, executablePath, baseURL, project] = process.argv.slice(2)
const { chromium } = require(playwrightDirectory)
const projectURL = baseURL + '/project/' + project
const api = projectURL + '/python'

async function main() {
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const context = await browser.newContext({ viewport: { width: 1440, height: 1000 }, locale: 'en-US' })
    await context.addCookies([{
      name: 'syntrofic_tex_session',
      value: process.env.SYNTROFIC_TEX_PYTHON_BROWSER_SESSION,
      url: baseURL,
      httpOnly: true,
      sameSite: 'Lax',
    }])
    const page = await context.newPage()
    page.setDefaultTimeout(20000)
    const errors = []
    page.on('pageerror', error => errors.push(error.stack))
    await page.goto(projectURL)
    const tree = page.locator('.file-tree-inner')
    await tree.getByText('main.py', { exact: true }).click()
    await page.locator('.cm-content').getByText('helper.VALUE + 22', { exact: true }).waitFor()
    await page.locator('.cm-content .cm-line').last().click()
    await page.keyboard.press('End')
    await page.keyboard.press('Enter')
    await page.keyboard.insertText('43')
    const run = page.getByRole('button', { name: 'Run Python code' })
    const stop = page.getByRole('button', { name: 'Stop Python execution' })
    const pane = page.locator('.ide-redesign-python-output-pane')
    const [started] = await Promise.all([
      page.waitForResponse(response => response.url() === api && response.request().method() === 'POST'),
      run.click(),
    ])
    assert.equal(started.status(), 202)
    await pane.locator('.ide-redesign-python-output-pane-line-stdout').getByText('正在运行 Python').waitFor()
    await stop.waitFor()
    await pane.locator('.ide-redesign-python-output-pane-line-stderr').getByText('Python stderr fixture').waitFor()
    await pane.getByText('43', { exact: true }).waitFor()
    await run.waitFor()
    const generated = tree.getByRole('treeitem', { name: 'generated', exact: true })
    await generated.waitFor()
    if (await generated.getAttribute('aria-expanded') === 'false') {
      await generated.getByText('generated', { exact: true }).click()
    }
    await tree.getByText('result.txt', { exact: true }).click()
    await page.locator('.cm-content').getByText('42', { exact: true }).waitFor()

    await tree.getByText('sleep.py', { exact: true }).click()
    await page.locator('.cm-content').getByText(/should not be saved/).waitFor()
    await run.click()
    await pane.getByText('waiting to be stopped').waitFor()
    const [cancelled] = await Promise.all([
      page.waitForResponse(response => response.url().startsWith(api + '/') && response.request().method() === 'DELETE'),
      stop.click(),
    ])
    assert.equal(cancelled.status(), 204)
    const result = await page.request.get(cancelled.url() + '/events')
    assert.equal(result.status(), 200)
    const terminal = (await result.text()).trim().split('\n').map(line => JSON.parse(line)).at(-1)
    assert.equal(terminal.status, 'terminated')
    assert.deepEqual(terminal.files, [])
    await pane.getByText('Execution interrupted').waitFor()
    assert.equal(await tree.getByText('unexpected.txt', { exact: true }).count(), 0)
    assert.deepEqual(errors, [])
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
