const assert = require('node:assert/strict')
const fs = require('node:fs/promises')
const os = require('node:os')
const path = require('node:path')

async function showUpload(page) {
  await page.getByTestId('file-tree').getByRole('button', { name: 'Upload', exact: true }).click()
  return page.getByRole('dialog')
}

function item(editor, name) {
  return editor.getByTestId('file-tree').getByRole('treeitem', { name, exact: true })
}

function uploadResponse(page, projectPath) {
  return page.waitForResponse(response => new URL(response.url()).pathname === projectPath + '/upload')
}

module.exports = async function verifyEditorUpload(page, peer, projectPath, rootDocument) {
  let dialog = await showUpload(page)
  const [fileResponse] = await Promise.all([
    uploadResponse(page, projectPath),
    dialog.locator('input[type="file"]:not([webkitdirectory])').setInputFiles([
      { name: 'upload-note.tex', mimeType: 'text/plain', buffer: Buffer.from('% 从文件选择器上传') },
      { name: 'upload-data.bin', mimeType: 'application/octet-stream', buffer: Buffer.from([0, 1, 2]) },
    ]),
  ])
  assert.equal(fileResponse.status(), 200)
  await Promise.all([item(peer, 'upload-note.tex').waitFor(), item(peer, 'upload-data.bin').waitFor()])
  await dialog.waitFor({ state: 'hidden' })

  const temp = await fs.mkdtemp(path.join(os.tmpdir(), 'syntrofic-editor-upload-'))
  try {
    const directory = path.join(temp, 'uploaded-folder')
    await fs.mkdir(path.join(directory, 'nested-folder'), { recursive: true })
    await fs.writeFile(path.join(directory, 'nested-folder', 'folder-note.tex'),
      '% 文件夹上传\n\\label{章节:验收}')
    dialog = await showUpload(page)
    const [folderResponse] = await Promise.all([
      uploadResponse(page, projectPath),
      dialog.locator('input[type="file"][webkitdirectory]').setInputFiles(directory),
    ])
    assert.equal(folderResponse.status(), 200)
    await dialog.waitFor({ state: 'hidden' })
    await item(peer, 'uploaded-folder').getByText('uploaded-folder', { exact: true }).click()
    await item(peer, 'nested-folder').getByText('nested-folder', { exact: true }).click()
    await item(peer, 'folder-note.tex').waitFor()
  } finally {
    await fs.rm(temp, { recursive: true, force: true })
  }

  const rootPath = projectPath + '/doc/' + rootDocument + '/download'
  const current = await page.request.get(new URL(rootPath, page.url()).href)
  assert.equal(current.status(), 200)
  const marker = '% 上传版本替换原文件'
  const updated = (await current.text()) + '\n' + marker
  dialog = await showUpload(page)
  await dialog.locator('input[type="file"]:not([webkitdirectory])').setInputFiles({
    name: 'main.tex', mimeType: 'text/plain', buffer: Buffer.from(updated),
  })
  const [replaced] = await Promise.all([
    uploadResponse(page, projectPath),
    dialog.getByRole('button', { name: 'Overwrite', exact: true }).click(),
  ])
  assert.equal(replaced.status(), 200)
  const result = await replaced.json()
  assert.equal(result.entity_id, rootDocument)
  await peer.locator('.cm-content').getByText(marker, { exact: true }).waitFor()

  await page.getByRole('tab', { name: 'Project search', exact: true }).click()
  const search = page.getByRole('search', { name: 'Search all project files' })
  await search.getByRole('searchbox').fill('文件夹上传')
  await search.getByRole('button', { name: 'Search', exact: true }).click()
  await page.getByRole('option', { name: /文件夹上传/ }).click()
  await page.locator('.cm-content').getByText('% 文件夹上传', { exact: true }).waitFor()

  assert.match(await page.locator('.cm-content').textContent(), /章节:验收/)
}
