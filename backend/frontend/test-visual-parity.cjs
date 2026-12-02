const assert = require('node:assert/strict')
const fs = require('node:fs/promises')
const path = require('node:path')

const [playwright, executablePath, productURL, productID, referenceFile, outputDir] = process.argv.slice(2)
const { chromium } = require(playwright)

const viewports = {
  desktop: { width: 1400, height: 900 },
  narrow: { width: 390, height: 844 },
}

function localOrigin(value) {
  const url = new URL(value)
  assert.ok(['127.0.0.1', '[::1]', 'localhost'].includes(url.hostname), 'Visual comparisons require loopback fixtures')
  return url.origin
}

async function capture(page, name, screenshots) {
  await page.mouse.move(0, 0)
  await page.evaluate(async () => {
    await document.fonts.ready
    await new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve)))
  })
  const image = await page.screenshot({ animations: 'disabled', caret: 'hide' })
  const dom = await page.evaluate(() => {
    const describe = element => {
      const rect = element.getBoundingClientRect()
      return {
        role: element.getAttribute('role'),
        label: element.getAttribute('aria-label'),
        text: element.innerText.replaceAll(/\s+/g, ' ').trim(),
        box: [rect.x, rect.y, rect.width, rect.height].map(Math.round),
      }
    }
    const visible = selector => Array.from(document.querySelectorAll(selector))
      .filter(element => element.getBoundingClientRect().width && element.getBoundingClientRect().height)
      .map(describe)
    return {
      theme: document.body.dataset.theme,
      locale: document.documentElement.lang,
      headings: visible('h1, h2, h3, [role=heading]'),
      rows: visible('tr, [role=treeitem], [role=dialog]'),
      controls: visible('button:not([disabled]), [role=button]:not([aria-disabled=true])'),
    }
  })
  screenshots.set(name, { image, dom })
}

async function captureTarget(browser, target, mode, viewport, colorScheme, name, email, time) {
  const context = await browser.newContext({
    baseURL: target.origin, storageState: target.storageState,
    viewport, colorScheme, locale: 'en-US', timezoneId: 'UTC',
    deviceScaleFactor: 1, reducedMotion: 'reduce', serviceWorkers: 'block',
  })
  try {
    await context.route('**/*', route => new URL(route.request().url()).origin === target.origin
      ? route.continue() : route.abort())
    if (target.session) {
      await context.addCookies([{ name: 'syntrofic_tex_session', value: target.session, url: target.origin }])
    }
    const page = await context.newPage()
    page.setDefaultTimeout(45000)
    await page.clock.setFixedTime(time)
    const screenshots = new Map()
    const ready = () => page.waitForFunction(expected =>
      document.body.dataset.theme === expected && !document.body.dataset.initialTheme,
    colorScheme === 'light' ? 'light' : 'default')

    assert.equal((await page.goto('/project', { waitUntil: 'domcontentloaded' })).status(), 200)
    await page.getByRole('link', { name, exact: true }).waitFor()
    await ready()
    await capture(page, 'project-list', screenshots)

    assert.equal((await page.goto('/project/' + target.id, { waitUntil: 'domcontentloaded' })).status(), 200)
    await page.locator('.cm-content').getByText('\\section{Introduction}', { exact: true }).waitFor()
    await ready()
    if (mode === 'desktop') await page.locator('.pdfjs-viewer canvas').first().waitFor()
    const tree = page.getByTestId('file-tree')
    const sections = tree.getByRole('treeitem', { name: 'sections', exact: true })
    if (!await tree.isVisible()) {
      await capture(page, 'editor', screenshots)
      await page.locator('.ide-rail').getByRole('button', { name: 'File tree', exact: true }).click()
    }
    await sections.waitFor()
    if (!screenshots.has('editor')) await capture(page, 'editor', screenshots)
    const child = tree.getByRole('treeitem', { name: 'intro.tex', exact: true })
    if (!await child.isVisible()) await sections.click()
    await child.waitFor()
    await capture(page, 'file-tree-expanded', screenshots)

    if (mode === 'desktop') {
      const dialog = page.getByRole('dialog')
      await tree.getByRole('button', { name: 'New file', exact: true }).click()
      await dialog.getByRole('heading', { name: /^add files$/i }).waitFor()
      await capture(page, 'new-file', screenshots)
      await dialog.getByRole('button', { name: 'Cancel', exact: true }).click()
      await dialog.waitFor({ state: 'hidden' })

      await page.getByRole('button', { name: 'Share', exact: true }).click()
      await dialog.getByText(email, { exact: true }).waitFor()
      await capture(page, 'share', screenshots)
      await dialog.locator('.modal-footer').getByRole('button', { name: 'Close', exact: true }).click()
      await dialog.waitFor({ state: 'hidden' })

      await page.locator('.ide-rail').getByRole('button', { name: 'Settings', exact: true }).click()
      await page.locator('#ide-settings-tabs-tab-appearance').click()
      await page.locator('#overallTheme').waitFor()
      await capture(page, 'appearance', screenshots)
    }
    return screenshots
  } finally {
    await context.close()
  }
}

async function compare(page, upstream, product) {
  return page.evaluate(async images => {
    const [left, right] = await Promise.all(images.map(async source => {
      const image = new Image()
      image.src = 'data:image/png;base64,' + source
      await image.decode()
      return image
    }))
    const canvas = document.createElement('canvas')
    const { width, height } = left
    if (right.width !== width || right.height !== height) throw new Error('Mismatched raster dimensions')
    canvas.width = width
    canvas.height = height
    const context = canvas.getContext('2d', { willReadFrequently: true })
    context.drawImage(left, 0, 0)
    const expected = context.getImageData(0, 0, width, height)
    context.drawImage(right, 0, 0)
    const actual = context.getImageData(0, 0, width, height)
    const diff = context.createImageData(width, height)
    let changedPixels = 0
    let minX = width, minY = height, maxX = -1, maxY = -1
    for (let pixel = 0; pixel < width * height; pixel++) {
      const index = 4 * pixel
      const x = pixel % width
      const y = Math.floor(pixel / width)
      const changed = [0, 1, 2, 3].some(channel => expected.data[index + channel] !== actual.data[index + channel])
      if (changed) {
        changedPixels++
        minX = Math.min(minX, x)
        minY = Math.min(minY, y)
        maxX = Math.max(maxX, x)
        maxY = Math.max(maxY, y)
      }
      const tone = Math.round((actual.data[index] + actual.data[index + 1] + actual.data[index + 2]) / 6 + 127)
      diff.data.set(changed ? [255, 0, 138, 255] : [tone, tone, tone, 255], index)
    }
    context.putImageData(diff, 0, 0)
    return {
      width, height, changedPixels,
      bounds: changedPixels ? [minX, minY, maxX + 1, maxY + 1] : null,
      diff: changedPixels ? canvas.toDataURL().split(',')[1] : null,
    }
  }, [upstream.toString('base64'), product.toString('base64')])
}

async function main() {
  const reference = JSON.parse(await fs.readFile(referenceFile, 'utf8'))
  const upstream = {
    origin: localOrigin(reference.baseURL), id: reference.projectID,
    storageState: path.resolve(path.dirname(referenceFile), reference.storageState),
  }
  const product = { origin: localOrigin(productURL), id: productID, session: process.env.SYNTROFIC_TEX_VISUAL_SESSION }
  assert.ok(upstream.id && product.session)
  const time = new Date(reference.lastUpdated)
  time.setUTCMinutes(time.getUTCMinutes() + 5)
  await fs.mkdir(outputDir, { recursive: true })
  const browser = await chromium.launch({ executablePath, headless: true })
  try {
    const analysis = await browser.newPage()
    const report = {}
    for (const [mode, viewport] of Object.entries(viewports)) {
      for (const scheme of ['light', 'dark']) {
        const screenshots = []
        for (const target of [upstream, product]) {
          try {
            screenshots.push(await captureTarget(browser, target, mode, viewport, scheme, reference.projectName, reference.email, time))
          } catch (error) {
            throw new Error(`${target === upstream ? 'Upstream' : 'Go'} ${mode}/${scheme}: ${error.message}`)
          }
        }
        const [left, right] = screenshots
        assert.deepEqual([...left.keys()], [...right.keys()])
        for (const [name, raw] of left) {
          const candidate = right.get(name)
          const key = `${mode}-${scheme}-${name}`
          const { diff, ...metrics } = await compare(analysis, raw.image, candidate.image)
          report[key] = metrics
          const output = file => path.join(outputDir, key + '-' + file)
          await Promise.all([
            fs.writeFile(output('upstream.png'), raw.image), fs.writeFile(output('go.png'), candidate.image),
            fs.writeFile(output('dom.json'), JSON.stringify({ upstream: raw.dom, go: candidate.dom }, null, 2)),
            diff ? fs.writeFile(output('diff.png'), Buffer.from(diff, 'base64')) : fs.rm(output('diff.png'), { force: true }),
          ])
          console.log(`${key}: ${metrics.changedPixels}/${metrics.width * metrics.height} pixels changed`)
        }
      }
    }
    await fs.writeFile(path.join(outputDir, 'report.json'), JSON.stringify(report, null, 2) + '\n')
  } finally {
    await browser.close()
  }
}

main().catch(error => {
  console.error(error.message)
  process.exitCode = 1
})
