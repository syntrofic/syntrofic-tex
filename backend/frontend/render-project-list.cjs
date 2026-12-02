const { cpSync, mkdirSync, readFileSync, realpathSync, writeFileSync } = require('node:fs')
const { createRequire } = require('node:module')
const path = require('node:path')

const [source, destination] = process.argv.slice(2)
const webDirectory = realpathSync(source)
const fromWeb = createRequire(path.join(webDirectory, 'package.json'))
const pug = fromWeb('pug')
const pugRuntime = fromWeb('pug-runtime')
const i18next = fromWeb('i18next')
const settings = fromWeb('@overleaf/settings')
const packageVersions = fromWeb('./app/src/infrastructure/PackageVersions.js')

const csrf = 'SYNTROFIC_PROJECT_CSRF_PLACEHOLDER'
const user = 'SYNTROFIC_PROJECT_USER_PLACEHOLDER'
const userId = 'SYNTROFIC_PROJECT_USER_ID_PLACEHOLDER'
const email = 'SYNTROFIC_PROJECT_EMAIL_PLACEHOLDER'
const sessionEmail = 'SYNTROFIC_PROJECT_SESSION_EMAIL_PLACEHOLDER'
const nonce = 'SYNTROFIC_PROJECT_NONCE_PLACEHOLDER'

async function main() {
  const publicDirectory = path.join(webDirectory, 'public')
  const manifest = JSON.parse(readFileSync(path.join(publicDirectory, 'manifest.json'), 'utf8'))
  const lang = process.env.SYNTROFIC_TEX_UI_LOCALE || settings.i18n.defaultLng || 'en'
  if (!Object.hasOwn(settings.translatedLanguages, lang)) {
    throw new Error('Unsupported upstream translation: ' + lang)
  }
  const resources = Object.fromEntries([...new Set(['en', lang])].map(code => [
    code,
    {
      translation: JSON.parse(readFileSync(path.join(webDirectory, 'locales', code + '.json'), 'utf8')),
    },
  ]))
  const translations = i18next.createInstance()
  await translations.init({
    lng: lang,
    resources,
    fallbackLng: 'en',
    compatibilityJSON: 'v3',
    interpolation: {
      prefix: '__',
      suffix: '__',
      unescapeSuffix: 'HTML',
      defaultVariables: { appName: settings.appName },
    },
  })
  const translate = translations.getFixedT(lang)

  function asset(key) {
    const filename = manifest[key]
    if (typeof filename !== 'string' || !filename.startsWith('/')) {
      throw new Error('Missing public path in webpack manifest: ' + key)
    }
    return filename
  }

  let runtimeEmitted = false
  const locals = {
    settings,
    nav: settings.nav,
    currentLngCode: lang,
    currentUrl: '/project',
    csrfToken: csrf,
    scriptNonce: nonce,
    deferScripts: true,
    title: 'your_projects',
    projectDashboardReact: true,
    showThinFooter: true,
    initialTheme: 'system',
    userSettings: { overallTheme: 'system' },
    overallThemes: [
      { name: 'Dark', val: '' },
      { name: 'Light', val: 'light-' },
      { name: 'System', val: 'system' },
    ],
    tags: [],
    notifications: [],
    notificationsInstitution: [],
    allInReconfirmNotificationPeriods: [],
    userAffiliations: [],
    userEmails: [],
    inactiveTutorials: [],
    groupSubscriptionsPendingEnrollment: [],
    portalTemplates: [],
    user: { toJSON: () => user },
    getSessionUser: () => ({ email: sessionEmail }),
    getUserEmail: () => email,
    getLoggedInUserId: () => userId,
    hasFeature: () => false,
    hasAdminAccess: () => false,
    hasAdminCapability: () => false,
    hasNonAdminDomainCapability: () => false,
    canRedirectToAdminDomain: () => false,
    translate,
    cloneAndTranslateText: items =>
      (items || []).map(item => ({ ...item, translatedText: translate(item.text) })),
    buildCssPath: () => asset('main-style.css'),
    buildJsPath: asset,
    buildBaseAssetPath: () => '/',
    buildImgPath: filename => '/img/' + filename,
    entrypointStyles: name => manifest.entrypoints[name].assets.css || [],
    entrypointScripts: name => {
      const files = manifest.entrypoints[name].assets.js || []
      const scripts = runtimeEmitted ? files.filter(file => file !== manifest['runtime.js']) : files
      runtimeEmitted = true
      return scripts
    },
    mathJaxPath: '/js/libs/' + packageVersions.lib('mathjax') + '/tex-svg.js',
    dictionariesRoot: '/js/dictionaries/' + packageVersions.version.dictionaries + '/',
    ExposedSettings: {
      isOverleaf: false,
      env: 'production',
      appName: settings.appName,
      siteUrl: settings.siteUrl,
      adminEmail: settings.adminEmail,
      emailConfirmationDisabled: true,
      maxEntitiesPerProject: settings.maxEntitiesPerProject,
      maxUploadSize: settings.maxUploadSize,
      projectUploadTimeout: settings.projectUploadTimeout,
      templateLinks: settings.templateLinks,
      wikiEnabled: Boolean(settings.proxyLearn),
      templatesEnabled: Boolean(settings.templates?.user_id),
      enablePandocConversions: settings.enablePandocConversions,
    },
  }

  let page = pug.renderFile(path.join(webDirectory, 'app/views/project/list-react.pug'), locals)
  function bind(marker, expression) {
    if (!page.includes(marker)) {
      throw new Error('Upstream project list no longer renders expected data: ' + marker)
    }
    page = page.replaceAll(marker, expression)
  }
  bind(csrf, '{{ .CSRFToken }}')
  bind(user, '{{ json .User }}')
  bind(email, '{{ .User.Email }}')
  bind(userId, '{{ .User.ID }}')
  bind(pugRuntime.escape(JSON.stringify(sessionEmail)), '{{ json .User.Email }}')
  bind(nonce, '{{ .ScriptNonce }}')

  mkdirSync(destination, { recursive: true })
  cpSync(publicDirectory, path.join(destination, 'public'), {
    recursive: true,
    filter: file => !file.endsWith('.map'),
  })
  writeFileSync(path.join(destination, 'project-list.gohtml'), page)
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
