const path = require('node:path')

const original = require(path.join(process.cwd(), 'webpack.config.prod.js'))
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

module.exports = { ...original, entry }
