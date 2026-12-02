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
const projectId = 'SYNTROFIC_EDITOR_ID_PLACEHOLDER'
const projectName = 'SYNTROFIC_EDITOR_NAME_PLACEHOLDER'
const compileSettings = 'SYNTROFIC_EDITOR_COMPILE_SETTINGS_PLACEHOLDER'
const invitationToken = 'SYNTROFIC_INVITATION_TOKEN_PLACEHOLDER'
const sharingLinkVariant = 'SYNTROFIC_REUSABLE_LINK_VARIANT_PLACEHOLDER'
const restrictedTokenVariant = 'SYNTROFIC_RESTRICTED_TOKEN_VARIANT_PLACEHOLDER'
const tokenCapabilities = '[&quot;SYNTROFIC_TOKEN_CAPABILITIES_PLACEHOLDER&quot;]'
const tokenPostURL = 'SYNTROFIC_TOKEN_POST_URL_PLACEHOLDER'
const pandocEnabled = 'SYNTROFIC_PANDOC_ENABLED_PLACEHOLDER'

function editorThemes(controller, name) {
  const begin = 'const ' + name + ' = ['
  const start = controller.indexOf(begin)
  const end = controller.indexOf('\n]', start)
  if (start < 0 || end < 0) throw new Error('Missing upstream editor themes: ' + name)
  return controller.slice(start + begin.length, end).trim().split('\n').map(line => {
    const pattern = /^\s*\{ name: '([a-z_]+)', dark: (true|false) \},$/
    const match = line.match(pattern)
    if (!match) throw new Error('Unsupported upstream theme entry: ' + line)
    return { name: match[1], dark: match[2] === 'true' }
  })
}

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
    moduleIncludes: () => '',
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
      ieeeBrandId: settings.ieeeBrandId,
      emailConfirmationDisabled: true,
      maxEntitiesPerProject: settings.maxEntitiesPerProject,
      maxUploadSize: settings.maxUploadSize,
      projectUploadTimeout: settings.projectUploadTimeout,
      textExtensions: settings.textExtensions,
      editableFilenames: settings.editableFilenames,
      validRootDocExtensions: settings.validRootDocExtensions,
      fileIgnorePattern: settings.fileIgnorePattern,
      templateLinks: settings.templateLinks,
      wikiEnabled: Boolean(settings.proxyLearn),
      templatesEnabled: Boolean(settings.templates?.user_id),
      enablePandocConversions: pandocEnabled,
    },
  }

  function render(source, pageLocals, replacements, optionalCommonMarkers = false) {
    runtimeEmitted = false
    let page = pug.renderFile(path.join(webDirectory, source), { ...locals, ...pageLocals })
    // Preserve the glob's consecutive braces without opening a Go template action.
    const glob = pugRuntime.escape(JSON.stringify(settings.fileIgnorePattern))
    page = page.replaceAll(glob, glob.replaceAll('{{', '\\u007b\\u007b'))
    const common = {
      [csrf]: '{{ .CSRFToken }}',
      [user]: '{{ json .User }}',
      [email]: '{{ .User.Email }}',
      [userId]: '{{ .User.ID }}',
      [pugRuntime.escape(JSON.stringify(sessionEmail))]: '{{ json .User.Email }}',
      [nonce]: '{{ .ScriptNonce }}',
      [pugRuntime.escape(JSON.stringify(pandocEnabled))]: '{{ if .PandocConversions }}true{{ else }}false{{ end }}',
    }
    for (const [marker, expression] of Object.entries({ ...common, ...replacements })) {
      if (!page.includes(marker)) {
        if (optionalCommonMarkers && Object.hasOwn(common, marker)) continue
        throw new Error('Upstream page no longer renders expected data: ' + source + ' ' + marker)
      }
      page = page.replaceAll(marker, expression)
    }
    return page
  }

  const projectList = render('app/views/project/list-react.pug', {})
  const controller = readFileSync(path.join(webDirectory, 'app/src/Features/Project/ProjectController.mjs'), 'utf8')
  const editor = render('app/views/project/ide-react.pug', {
    title: projectName,
    currentUrl: '/project/' + projectId,
    fixedSizeDocument: true,
    metadata: { viewport: false },
    showThinFooter: true,
    initialLoadingScreenTheme: 'system',
    project_id: projectId,
    projectName,
    user: { inactiveTutorials: [], toJSON: () => user },
    userSettings: {
      mode: 'none',
      editorTheme: 'textmate',
      editorLightTheme: 'textmate',
      editorDarkTheme: 'overleaf_dark',
      overallTheme: 'system',
      fontSize: 12,
      autoComplete: true,
      autoPairDelimiters: true,
      pdfViewer: 'pdfjs',
      previewTabs: false,
      fontFamily: 'lucida',
      lineHeight: 'normal',
      mathPreview: true,
      breadcrumbs: false,
      editorTabs: true,
      nonBlinkingCursor: false,
      referencesSearchMode: 'advanced',
      darkModePdf: false,
      floatingMenu: true,
    },
    capabilities: ['SYNTROFIC_TOKEN_CAPABILITIES_PLACEHOLDER'],
    isTokenMember: restrictedTokenVariant,
    isRestrictedTokenMember: restrictedTokenVariant,
    splitTestVariants: {
      'sharing-updates': sharingLinkVariant,
      'sharing-updates-new-link': sharingLinkVariant,
      'revert-file': settings.splitTestOverrides['revert-file'],
      'revert-project': settings.splitTestOverrides['revert-project'],
      'chat-edit-delete': 'enabled',
      'export-docx': settings.splitTestOverrides['export-docx'],
      'export-markdown': settings.splitTestOverrides['export-markdown'],
      'export-html': settings.splitTestOverrides['export-html'],
    },
    learnedWords: [],
    projectTags: [],
    showSymbolPalette: true,
    symbolPaletteAvailable: true,
    compileSettings: { toJSON: () => compileSettings },
    defaultLatexCompiler: settings.defaultLatexCompiler,
    maxDocLength: settings.max_doc_length,
    maxReconnectGracefullyIntervalMs: settings.maxReconnectGracefullyIntervalMs,
    imageNames: (settings.allowedImageNames || []).map(image => ({
      ...image,
      allowed: !image.alphaOnly && !image.monthlyExperimental,
      rolling: image.monthlyExperimental,
    })),
    languages: settings.languages,
    editorThemes: editorThemes(controller, 'THEME_LIST'),
    legacyEditorThemes: editorThemes(controller, 'LEGACY_THEME_LIST'),
    otMigrationStage: 0,
  }, {
    [projectId]: '{{ .Project.ID }}',
    [projectName]: '{{ .Project.Name }}',
    [compileSettings]: '{&quot;compileTimeout&quot;:{{ .Project.Features.CompileTimeout }}}',
    [sharingLinkVariant]: '{{ if .Project.SharingLinksEnabled }}enabled{{ else }}disabled{{ end }}',
    [`content="${restrictedTokenVariant}"`]: '{{ if .Project.RestrictedTokenMember }}content=""{{ end }}',
    [tokenCapabilities]: '[{{ if not .Project.RestrictedTokenMember }}&quot;chat&quot;{{ if .Project.SharingLinksEnabled }},{{ end }}{{ end }}' +
      '{{ if .Project.SharingLinksEnabled }}&quot;link-sharing&quot;{{ end }}]',
  })

  const invite = render('app/views/project/invite/show.pug', {
    title: 'Project Invite',
    showThinFooter: true,
    token: invitationToken,
    projectName,
    projectId,
  }, {
    [invitationToken]: '{{ .Token }}',
    [projectId]: '{{ .ProjectID }}',
    [projectName]: '{{ .ProjectName }}',
  }, true)
  const invalidInvite = render('app/views/project/invite/not-valid.pug', {
    title: 'Invalid Invite',
    showThinFooter: true,
  }, {}, true)
  const tokenAccess = render('app/views/project/token/access-react.pug', {
    title: 'Project Invite',
    showThinFooter: true,
    postUrl: tokenPostURL,
    splitTestVariants: { 'sharing-updates': 'enabled' },
  }, { [tokenPostURL]: '{{ .PostURL }}' }, true)

  mkdirSync(destination, { recursive: true })
  const assets = path.join(destination, 'public')
  cpSync(publicDirectory, assets, {
    recursive: true,
    filter: file => !file.endsWith('.map'),
  })
  const socketAssets = path.join(assets, 'socket.io')
  mkdirSync(socketAssets, { recursive: true })
  writeFileSync(
    path.join(socketAssets, 'socket.io.js'),
    readFileSync(fromWeb.resolve('socket.io-client/dist/socket.io.min.js'))
  )
  writeFileSync(path.join(destination, 'project-list.gohtml'), projectList)
  writeFileSync(path.join(destination, 'editor.gohtml'), editor)
  writeFileSync(path.join(destination, 'project-invite.gohtml'), invite)
  writeFileSync(path.join(destination, 'project-invite-not-valid.gohtml'), invalidInvite)
  writeFileSync(path.join(destination, 'token-access.gohtml'), tokenAccess)
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
