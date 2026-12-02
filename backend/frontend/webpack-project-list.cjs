const path = require('node:path')

const original = require(path.join(process.cwd(), 'webpack.config.prod.js'))
const names = [
  'main-style', 'pages/project-list', 'pages/ide', 'pages/project-invite',
  'pages/project-invite-not-valid', 'pages/token-access', 'bootstrap', 'tracking',
]
const entry = Object.fromEntries(names.map(name => {
  if (!original.entry[name]) throw new Error('Missing upstream webpack entry: ' + name)
  return [name, original.entry[name]]
}))

module.exports = { ...original, entry }
