const path = require('node:path')

const original = require(path.join(process.cwd(), 'webpack.config.prod.js'))

// webpack-assets-manifest names a chunk alias "<chunk><ext>" from the last
// file of that extension. Webpack does not keep that file order stable.
// Leave script, style, source map, and license aliases as the plugin wrote them.
const stableAliasExtensions = new Set(['.js', '.mjs', '.cjs', '.css', '.map', '.txt'])

class StableChunkAssetAliasPlugin {
  apply(compiler) {
    compiler.hooks.thisCompilation.tap('StableChunkAssetAliasPlugin', compilation => {
      compilation.hooks.processAssets.tap({
        name: 'StableChunkAssetAliasPlugin',
        stage: compiler.webpack.Compilation.PROCESS_ASSETS_STAGE_REPORT + 1,
      }, () => {
        const asset = compilation.getAsset('manifest.json')
        if (!asset) return
        const manifest = JSON.parse(asset.source.source())
        const publicPath = compiler.options.output.publicPath
        if (typeof publicPath !== 'string' || publicPath === 'auto') return
        let changed = false
        for (const chunk of compilation.chunks) {
          if (!chunk.name) continue
          const grouped = new Map()
          for (const filename of [...chunk.files, ...chunk.auxiliaryFiles].sort()) {
            const extension = path.extname(filename).toLowerCase()
            if (!extension || stableAliasExtensions.has(extension)) continue
            const group = grouped.get(extension)
            if (group) group.push(filename)
            else grouped.set(extension, [filename])
          }
          for (const [extension, filenames] of grouped) {
            if (filenames.length < 2) continue
            const key = chunk.name + extension
            const chosen = publicPath + filenames[filenames.length - 1].replace(/^\/+/, '')
            if (typeof manifest[key] === 'string' && manifest[key] !== chosen) {
              manifest[key] = chosen
              changed = true
            }
          }
        }
        if (!changed) return
        compilation.updateAsset(
          'manifest.json',
          new compiler.webpack.sources.RawSource(JSON.stringify(manifest, null, 2))
        )
      })
    })
  }
}
const names = [
  'main-style', 'pages/project-list', 'pages/ide', 'pages/project-invite',
  'pages/project-invite-not-valid', 'pages/token-access', 'pages/user/settings',
  'modules/template-gallery/pages/template-gallery', 'modules/template-gallery/pages/template',
  'modules/open-in-overleaf/pages/devs/devs',
  'modules/admin-tools/pages/admin-users', 'modules/admin-tools/pages/admin-user',
  'modules/admin-tools/pages/admin-projects', 'modules/admin-tools/pages/admin-project',
  'bootstrap', 'marketing', 'tracking',
]
const entry = Object.fromEntries(names.map(name => {
  if (!original.entry[name]) throw new Error('Missing upstream webpack entry: ' + name)
  return [name, original.entry[name]]
}))

module.exports = {
  ...original,
  entry,
  plugins: [...original.plugins, new StableChunkAssetAliasPlugin()],
}
