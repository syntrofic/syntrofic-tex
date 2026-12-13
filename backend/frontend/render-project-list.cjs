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
const detachRole = 'SYNTROFIC_EDITOR_DETACH_ROLE_PLACEHOLDER'
const ownerHasSharingUpdates = 'SYNTROFIC_OWNER_SHARING_UPDATES'
const wikiMetaEnabled = 'SYNTROFIC_WIKI_META_ENABLED'
const compileSettings = 'SYNTROFIC_EDITOR_COMPILE_SETTINGS_PLACEHOLDER'
const compileImageNames = 'SYNTROFIC_EDITOR_TEXLIVE_IMAGES_PLACEHOLDER'
const canUsePng2Pdf = 'SYNTROFIC_EDITOR_PNG2PDF_PLACEHOLDER'
const invitationToken = 'SYNTROFIC_INVITATION_TOKEN_PLACEHOLDER'
const sharingLinkVariant = 'SYNTROFIC_REUSABLE_LINK_VARIANT_PLACEHOLDER'
const restrictedTokenVariant = 'SYNTROFIC_RESTRICTED_TOKEN_VARIANT_PLACEHOLDER'
const tokenCapabilities = '[&quot;SYNTROFIC_TOKEN_CAPABILITIES_PLACEHOLDER&quot;]'
const tokenPostURL = 'SYNTROFIC_TOKEN_POST_URL_PLACEHOLDER'
const pandocEnabled = 'SYNTROFIC_PANDOC_ENABLED_PLACEHOLDER'
const dropboxAppName = 'SYNTROFIC_DROPBOX_APP_NAME'
const dropboxSuccess = 'SYNTROFIC_DROPBOX_LINK_SUCCESS'
const dropboxError = 'SYNTROFIC_DROPBOX_LINK_ERROR'
const gitBridgeEnabled = 'SYNTROFIC_GIT_BRIDGE_ENABLED'
const pythonEnabled = 'SYNTROFIC_PYTHON_RUNTIME_PLACEHOLDER'
const aiAvailable = 'SYNTROFIC_AI_AVAILABLE_PLACEHOLDER'
const pythonVariant = 'SYNTROFIC_PYTHON_VARIANT_PLACEHOLDER'
const symbolPaletteAvailable = 'SYNTROFIC_SYMBOL_PALETTE_AVAILABLE'
const preferenceSettings = 'SYNTROFIC_USER_SETTINGS_PLACEHOLDER'
const preferenceTheme = 'SYNTROFIC_INITIAL_THEME_PLACEHOLDER'
const learnedWords = 'SYNTROFIC_LEARNED_WORDS_PLACEHOLDER'
const inactiveTutorials = 'SYNTROFIC_INACTIVE_TUTORIALS_PLACEHOLDER'
const notificationsPlaceholder = 'SYNTROFIC_NOTIFICATIONS_PLACEHOLDER'
const projectTags = 'SYNTROFIC_PROJECT_TAGS_PLACEHOLDER'
const templateCategories = 'SYNTROFIC_TEMPLATE_CATEGORIES'
const templateEnabled = 'SYNTROFIC_TEMPLATE_ENABLED'
const templateManager = 'SYNTROFIC_TEMPLATE_MANAGER'
const templateCategory = 'SYNTROFIC_TEMPLATE_CATEGORY'
const templateDetail = 'SYNTROFIC_TEMPLATE_DETAIL'
const templateTitle = 'SYNTROFIC_TEMPLATE_TITLE'
const templateFormValues = {
  templateId: 'SYNTROFIC_TEMPLATE_ID',
  templateVersionId: 'SYNTROFIC_TEMPLATE_VERSION',
  name: 'SYNTROFIC_TEMPLATE_NAME',
  compiler: 'SYNTROFIC_TEMPLATE_COMPILER',
  imageName: 'SYNTROFIC_TEMPLATE_IMAGE',
  mainFile: 'SYNTROFIC_TEMPLATE_MAIN_FILE',
  language: 'SYNTROFIC_TEMPLATE_LANGUAGE',
}

const currentSessionTime = 'SYNTROFIC_CURRENT_SESSION_TIME_PLACEHOLDER'
const otherSessionTime = 'SYNTROFIC_OTHER_SESSION_TIME_PLACEHOLDER'
const adminResult = 'SYNTROFIC_ADMIN_RESULT_PLACEHOLDER'
const adminOptions = 'SYNTROFIC_ADMIN_OPTIONS_PLACEHOLDER'
const adminDetail = 'SYNTROFIC_ADMIN_DETAIL_PLACEHOLDER'
const openInOrigin = 'https://syntrofic-open-in-origin.invalid'
const siteURLMarker = 'https://syntrofic-site-url.invalid'
const openInArchive = 'SYNTROFIC_OPEN_IN_ARCHIVE_PLACEHOLDER'
const openInMessage = 'SYNTROFIC_OPEN_IN_MESSAGE_PLACEHOLDER'
const openInConfirmation = 'SYNTROFIC_OPEN_IN_CONFIRMATION_PLACEHOLDER'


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
  const defaultLocale = process.env.SYNTROFIC_TEX_UI_LOCALE || settings.i18n.defaultLng || 'en'
  if (!Object.hasOwn(settings.translatedLanguages, defaultLocale)) {
    throw new Error('Unsupported upstream translation: ' + defaultLocale)
  }
  const languages = Object.keys(settings.translatedLanguages)
  const resources = Object.fromEntries(languages.map(code => [
    code,
    {
      translation: JSON.parse(readFileSync(path.join(webDirectory, 'locales', code + '.json'), 'utf8')),
    },
  ]))
  const translations = i18next.createInstance()
  await translations.init({
    lng: defaultLocale,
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
  for (const locale of languages) {
    const output = locale === defaultLocale ? destination : path.join(destination, 'locales', locale)
    renderLocalizedPages(locale, translations.getFixedT(locale), manifest, output)
  }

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
}

function renderLocalizedPages(lang, translate, manifest, output) {

  function asset(key) {
    const filename = manifest[key]
    if (typeof filename !== 'string' || !filename.startsWith('/')) {
      throw new Error('Missing public path in webpack manifest: ' + key)
    }
    return filename
  }

  let runtimeEmitted = false
  const navLink = { text: 'templates', url: '/templates/all', class: 'subdued', translatedText: translate('templates') }
  const documentationLink = { text: 'Documentation', url: '/learn', class: 'subdued', translatedText: 'Documentation' }
  const navigation = { ...settings.nav, header_extras: [...settings.nav.header_extras, documentationLink] }
  const remoteGitURLs = {
    githubUrl: 'SYNTR0FIC_GITHUB_URL_MARKER',
    gitlabUrl: 'SYNTR0FIC_GITLAB_URL_MARKER',
    giteaUrl: 'SYNTR0FIC_GITEA_URL_MARKER',
  }
  const navMarker = pugRuntime.escape((settings.nav.header_extras.length > 0 ? ',' : '') + JSON.stringify(navLink))
  const documentationMarker = pugRuntime.escape(',' + JSON.stringify(documentationLink))
  const locals = {
    settings: {
      ...settings,
      proxyLearn: wikiMetaEnabled,
      i18n: {
        ...settings.i18n,
        persistLocale: true,
        subdomainLang: Object.fromEntries(Object.keys(settings.translatedLanguages).map(code => [
          code,
          { lngCode: code, url: '/user/settings' },
        ])),
      },
    },
    nav: navigation,
    currentLngCode: lang,
    currentUrl: '/project',
    csrfToken: csrf,
    scriptNonce: nonce,
    deferScripts: true,
    title: 'your_projects',
    projectDashboardReact: true,
    showThinFooter: true,
    initialTheme: preferenceTheme,
    userSettings: preferenceSettings,
    overallThemes: [
      { name: 'Dark', val: '' },
      { name: 'Light', val: 'light-' },
      { name: 'System', val: 'system' },
    ],
    tags: projectTags,
    notifications: notificationsPlaceholder,
    notificationsInstitution: [],
    allInReconfirmNotificationPeriods: [],
    userAffiliations: [],
    userEmails: [],
    inactiveTutorials,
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
    cloneAndTranslateText: items => {
      if (items === navigation.header_extras) items = settings.nav.header_extras
      const result = (items || []).map(item => ({ ...item, translatedText: translate(item.text) }))
      if (items === settings.nav.header_extras) result.push(navLink, documentationLink)
      return result
    },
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
      siteUrl: siteURLMarker,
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
      templateLinks: templateCategories,
      wikiEnabled: 'SYNTROFIC_WIKI_ENABLED',
      dropboxAppName,
      aiAvailable,
      ...remoteGitURLs,
      templatesEnabled: templateEnabled,
      enablePandocConversions: pandocEnabled,
      syntroficPythonRunner: pythonEnabled,
      hasLinkUrlFeature: 'SYNTROFIC_LINK_URL',
      hasLinkedProjectFileFeature: 'SYNTROFIC_LINK_PROJECT_FILE',
      hasLinkedProjectOutputFileFeature: 'SYNTROFIC_LINK_PROJECT_OUTPUT',
    },
  }

  function render(source, pageLocals, replacements, optionalCommonMarkers = false) {
    runtimeEmitted = false
    const values = { ...locals, ...pageLocals }
    if (!values.getLoggedInUserId()) values.settings = { ...settings, proxyLearn: wikiMetaEnabled }
    let page = pug.renderFile(path.join(webDirectory, source), {
      cache: true, ...values, currentUrlWithQueryParams: values.currentUrl,
    })
    // Preserve the glob's consecutive braces without opening a Go template action.
    const glob = pugRuntime.escape(JSON.stringify(settings.fileIgnorePattern))
    page = page.replaceAll('&quot;canDisplayAdminMenu&quot;:false',
      '&quot;canDisplayAdminMenu&quot;:{{ if .IsAdmin }}true{{ else }}false{{ end }}')
    page = page.replaceAll('&quot;canDisplayProjectUrlLookup&quot;:false',
      '&quot;canDisplayProjectUrlLookup&quot;:{{ if .IsAdmin }}true{{ else }}false{{ end }}')
    page = page.replaceAll(/<li\b[^>]*>\s*<a\b[^>]*href="\/learn"[^>]*>[^<]*<\/a>\s*<\/li>/g,
      item => '{{ if .WikiEnabled }}' + item + '{{ end }}')
    page = page.replaceAll(glob, glob.replaceAll('{{', '\\u007b\\u007b'))
    const common = {
      [navMarker]: '{{ if .TemplateCategories }}' + navMarker + '{{ end }}',
      [documentationMarker]: '{{ if .WikiEnabled }}' + (settings.nav.header_extras.length > 0 ? ',' : '{{ if .TemplateCategories }},{{ end }}') +
        documentationMarker.slice(1) + '{{ end }}',
      [csrf]: '{{ .CSRFToken }}',
      [user]: '{{ json .User }}',
      [email]: '{{ .User.Email }}',
      [userId]: '{{ .User.ID }}',
      [pugRuntime.escape(JSON.stringify(sessionEmail))]: '{{ json .User.Email }}',
      [nonce]: '{{ .ScriptNonce }}',
      [preferenceTheme]: '{{ .Preferences.InitialTheme }}',
      [pugRuntime.escape(JSON.stringify(templateCategories))]: '{{ if .TemplateCategories }}{{ json .TemplateCategories }}{{ else }}[]{{ end }}',
      [pugRuntime.escape(JSON.stringify(templateEnabled))]: '{{ if .TemplateCategories }}true{{ else }}false{{ end }}',
      ...Object.fromEntries(Object.entries(remoteGitURLs).map(([key, marker]) => [
        pugRuntime.escape(JSON.stringify(marker)),
        '{{ json (index .RemoteGitURLs "' + key.slice(0, -3) + '") }}',
      ])),
      [pugRuntime.escape(JSON.stringify(dropboxAppName))]: '{{ if .DropboxAppName }}{{ json .DropboxAppName }}{{ else }}&quot;Syntrofic TeX&quot;{{ end }}',
      [pugRuntime.escape(JSON.stringify(pandocEnabled))]: '{{ if .PandocConversions }}true{{ else }}false{{ end }}',
      [pugRuntime.escape(JSON.stringify(aiAvailable))]: '{{ if .AIAvailable }}true{{ else }}false{{ end }}',
      [pugRuntime.escape(JSON.stringify(pythonEnabled))]: '{{ if .PythonEnabled }}true{{ else }}false{{ end }}',
      [pugRuntime.escape(JSON.stringify('SYNTROFIC_WIKI_ENABLED'))]: '{{ if .WikiEnabled }}true{{ else }}false{{ end }}',
      [pugRuntime.escape(JSON.stringify('SYNTROFIC_LINK_URL'))]: '{{ if .LinkedFiles.URL }}true{{ else }}false{{ end }}',
      [pugRuntime.escape(JSON.stringify('SYNTROFIC_LINK_PROJECT_FILE'))]: '{{ if .LinkedFiles.ProjectFile }}true{{ else }}false{{ end }}',
      [pugRuntime.escape(JSON.stringify('SYNTROFIC_LINK_PROJECT_OUTPUT'))]: '{{ if .LinkedFiles.ProjectOutput }}true{{ else }}false{{ end }}',
      [pugRuntime.escape(JSON.stringify(siteURLMarker))]: '{{ if .PublicURL }}{{ json .PublicURL }}{{ else }}&quot;http://localhost&quot;{{ end }}',
    }
    for (const [marker, expression] of Object.entries({ ...common, ...replacements })) {
      if (!page.includes(marker)) {
        if (marker === navMarker || marker === documentationMarker || (optionalCommonMarkers && Object.hasOwn(common, marker))) continue
        throw new Error('Upstream page no longer renders expected data: ' + source + ' ' + marker)
      }
      page = page.replaceAll(marker, expression)
    }
    return page
  }

  const guestLocals = {
    getSessionUser: () => null,
    getLoggedInUserId: () => null,
    getUserEmail: () => '',
    translate: (key, options) => key === 'log_in'
      ? lang === 'zh-CN' || lang === 'zh' ? '登录或注册' : 'Sign in or Sign up'
      : translate(key, options),
  }

  const projectList = render('app/views/project/list-react.pug', {
    splitTestVariants: {
      'import-docx': settings.splitTestOverrides['import-docx'],
      'import-markdown': settings.splitTestOverrides['import-markdown'],
    },
  }, {
    [preferenceSettings]: '{{ json .UserSettings }}',
    [projectTags]: '{{ if .ProjectTags }}{{ json .ProjectTags }}{{ else }}[]{{ end }}',
    [notificationsPlaceholder]: '{{ if .NotificationsJSON }}{{ .NotificationsJSON }}{{ else }}[]{{ end }}',
    [inactiveTutorials]: '{{ if .Preferences.InactiveTutorials }}{{ json .Preferences.InactiveTutorials }}{{ else }}[]{{ end }}',
  })
  const controller = readFileSync(path.join(webDirectory, 'app/src/Features/Project/ProjectController.mjs'), 'utf8')
  const editorSource = 'app/views/project/ide-react.pug'
  const editorLocals = {
    title: projectName,
    currentUrl: '/project/' + projectId,
    fixedSizeDocument: true,
    metadata: { viewport: false },
    showThinFooter: true,
    initialLoadingScreenTheme: preferenceTheme,
    project_id: projectId,
    projectName,
    detachRole,
    ownerHasSharingUpdates,
    user: { inactiveTutorials, toJSON: () => user },
    capabilities: ['SYNTROFIC_TOKEN_CAPABILITIES_PLACEHOLDER'],
    isTokenMember: restrictedTokenVariant,
    isRestrictedTokenMember: restrictedTokenVariant,
    splitTestVariants: {
      'sharing-updates': sharingLinkVariant,
      'sharing-updates-new-link': sharingLinkVariant,
      'revert-file': settings.splitTestOverrides['revert-file'],
      'revert-project': settings.splitTestOverrides['revert-project'],
      'chat-edit-delete': 'enabled',
      'overleaf-code': pythonVariant,
      'export-docx': settings.splitTestOverrides['export-docx'],
      'export-markdown': settings.splitTestOverrides['export-markdown'],
      'export-html': settings.splitTestOverrides['export-html'],
    },
    learnedWords,
    projectTags,
    showSymbolPalette: true,
    gitBridgeEnabled,
    showTemplatesServerPro: templateManager,
    symbolPaletteAvailable,
    compileSettings: { toJSON: () => compileSettings },
    defaultLatexCompiler: settings.defaultLatexCompiler,
    maxDocLength: settings.max_doc_length,
    maxReconnectGracefullyIntervalMs: settings.maxReconnectGracefullyIntervalMs,
    imageNames: compileImageNames,
    canUsePng2Pdf,
    languages: settings.languages,
    editorThemes: editorThemes(controller, 'THEME_LIST'),
    legacyEditorThemes: editorThemes(controller, 'LEGACY_THEME_LIST'),
    otMigrationStage: 0,
  }
  const editorReplacements = {
    [projectId]: '{{ .Project.ID }}',
    [`content="${detachRole}"`]: '{{ if .DetachRole }}content="{{ .DetachRole }}"{{ end }}',
    [`content="${ownerHasSharingUpdates}"`]: '{{ if .Project.SharingLinksEnabled }}content=""{{ end }}',
    [`content="${wikiMetaEnabled}"`]: '{{ if .WikiEnabled }}content=""{{ end }}',
    [`content="${gitBridgeEnabled}"`]: '{{ if .GitBridgeEnabled }}content=""{{ end }}',
    [`content="${symbolPaletteAvailable}"`]: '{{ if .SymbolPaletteAvailable }}content=""{{ end }}',
    [`content="${templateManager}"`]: '{{ if .TemplateManager }}content=""{{ end }}',
    [projectName]: '{{ .Project.Name }}',
    [preferenceSettings]: '{{ json .UserSettings }}',
    [projectTags]: '{{ if .ProjectTags }}{{ json .ProjectTags }}{{ else }}[]{{ end }}',
    [inactiveTutorials]: '{{ if .Preferences.InactiveTutorials }}{{ json .Preferences.InactiveTutorials }}{{ else }}[]{{ end }}',
    [learnedWords]: '{{ json .LearnedWords }}',
    [compileSettings]: '{&quot;compileTimeout&quot;:{{ .Project.Features.CompileTimeout }}}',
    [compileImageNames]: '{{ if .Project.CompileImages }}{{ json .Project.CompileImages }}{{ else }}[]{{ end }}',
    [`content="${canUsePng2Pdf}"`]: '{{ if .Project.CanUsePNG2PDF }}content=""{{ end }}',
    [sharingLinkVariant]: '{{ if .Project.SharingLinksEnabled }}enabled{{ else }}disabled{{ end }}',
    [pythonVariant]: '{{ if .PythonEnabled }}enabled{{ else }}disabled{{ end }}',
    [`content="${restrictedTokenVariant}"`]: '{{ if .Project.RestrictedTokenMember }}content=""{{ end }}',
    [tokenCapabilities]: '[{{ if not .Project.RestrictedTokenMember }}&quot;chat&quot;{{ if .Project.SharingLinksEnabled }},{{ end }}{{ end }}' +
      '{{ if .Project.SharingLinksEnabled }}&quot;link-sharing&quot;{{ end }}]',
  }
  const editor = render(editorSource, editorLocals, editorReplacements)
  const guestEditor = render(editorSource, { ...editorLocals, ...guestLocals, anonymous: true }, editorReplacements, true)

  const inviteSource = 'app/views/project/invite/show.pug'
  const inviteLocals = {
    title: 'Project Invite',
    showThinFooter: true,
    token: invitationToken,
    projectName,
    projectId,
  }
  const inviteReplacements = {
    [invitationToken]: '{{ .Token }}',
    [projectId]: '{{ .ProjectID }}',
    [projectName]: '{{ .ProjectName }}',
  }
  const invite = render(inviteSource, inviteLocals, inviteReplacements, true)
  const guestInvite = render(inviteSource, { ...inviteLocals, ...guestLocals, user: null }, inviteReplacements, true)
  const invalidInvite = render('app/views/project/invite/not-valid.pug', {
    title: 'Invalid Invite',
    showThinFooter: true,
  }, {}, true)
  const tokenSource = 'app/views/project/token/access-react.pug'
  const tokenLocals = {
    title: 'Project Invite',
    showThinFooter: true,
    postUrl: tokenPostURL,
    splitTestVariants: { 'sharing-updates': 'enabled' },
  }
  const tokenReplacements = { [tokenPostURL]: '{{ .PostURL }}' }
  const tokenAccess = render(tokenSource, tokenLocals, tokenReplacements, true)
  const guestTokenAccess = render(tokenSource, { ...tokenLocals, ...guestLocals, user: null }, tokenReplacements, true)

  const accountSettings = render('app/views/user/settings.pug', {
    title: 'account_settings',
    currentUrl: '/user/settings',
    projectDashboardReact: false,
    externalAuthenticationSystemUsed: () => true,
    shouldAllowEditingDetails: false,
    hasPassword: false,
    oauthProviders: [],
    thirdPartyIds: {},
    labsExperiments: [],
    personalAccessTokens: [],
    gitBridgeEnabled,
    projectSyncSuccessMessage: dropboxSuccess,
    projectSyncErrorMessage: dropboxError,
    memberOfSSOEnabledGroups: [],
    capabilities: [],
  }, {
    [`content="${gitBridgeEnabled}"`]: '{{ if .GitBridgeEnabled }}content=""{{ end }}',
    [`content="${dropboxSuccess}"`]: '{{ if .DropboxFlash.Success }}content="' +
      pugRuntime.escape(translate('dropbox_successfully_linked_description')) + '"{{ end }}',
    [`content="${dropboxError}"`]: '{{ if .DropboxFlash.Key }}{{ if not .DropboxFlash.Success }}content="' +
      '{{ if eq .DropboxFlash.Key "dropbox_duplicate_names_error" }}' +
      pugRuntime.escape(translate('dropbox_duplicate_names_error')) + '{{ .DropboxFlash.Detail }}' +
      '{{ else if eq .DropboxFlash.Key "dropbox_already_linked_error" }}' +
      pugRuntime.escape(translate('dropbox_already_linked_error')) +
      '{{ else }}' + pugRuntime.escape(translate('generic_something_went_wrong')) +
      '{{ end }}"{{ end }}{{ end }}',
  }, true)

  const templateSource = 'modules/template-gallery/app/views/'
  const galleryLocals = {
    title: templateTitle,
    category: templateCategory,
    currentUrl: '/templates/all',
    projectDashboardReact: false,
  }
  const galleryMarkers = {
    [templateTitle]: '{{ if .Category }}' + pugRuntime.escape(translate('latex_templates')) + ' — {{ .Title }}{{ else }}' +
      pugRuntime.escape(translate('templates_page_title')) + '{{ end }}',
    [`content="${templateCategory}"`]: '{{ if .Category }}content="{{ .Category }}"{{ end }}',
  }
  const templateGallery = render(templateSource + 'template-gallery.pug', galleryLocals, galleryMarkers, true)
  const guestTemplateGallery = render(templateSource + 'template-gallery.pug',
    { ...galleryLocals, ...guestLocals, user: null }, galleryMarkers, true)
  const detailsLocals = {
    title: templateTitle,
    template: templateDetail,
    languages: settings.languages,
    hasAdminAccess: () => templateManager,
    currentUrl: '/templates/all',
    projectDashboardReact: false,
  }
  const detailsMarkers = {
    [templateTitle]: pugRuntime.escape(translate('template')) + ': {{ .Template.Name }}',
    [templateDetail]: '{{ json .Template }}',
    [`content="${templateManager}"`]: '{{ if .TemplateManager }}content=""{{ end }}',
    [`&quot;canDisplayAdminMenu&quot;:&quot;${templateManager}&quot;`]: '&quot;canDisplayAdminMenu&quot;:{{ if .IsAdmin }}true{{ else }}false{{ end }}',
  }
  const templateDetailPage = render(templateSource + 'template.pug', detailsLocals, detailsMarkers, true)
  const guestTemplateDetailPage = render(templateSource + 'template.pug',
    { ...detailsLocals, ...guestLocals, user: null }, detailsMarkers, true)
  const templateOpen = render(templateSource + 'new_from_template.pug', {
    ...templateFormValues,
    title: 'Opening template',
    projectDashboardReact: false,
  }, {
    [templateFormValues.templateId]: '{{ .Template.ID }}',
    [templateFormValues.templateVersionId]: '{{ .Template.Version }}',
    [templateFormValues.name]: '{{ .Template.Name }}',
    [templateFormValues.compiler]: '{{ .Template.Compiler }}',
    [templateFormValues.imageName]: '{{ .Template.ImageName }}',
    [templateFormValues.mainFile]: '{{ .Template.MainFile }}',
    [templateFormValues.language]: '{{ .Template.Language }}',
  }, true)

  const sessionLocals = {
    title: 'your_sessions',
    currentUrl: '/user/sessions',
    projectDashboardReact: false,
    currentSession: { ip_address: '—', session_created: currentSessionTime },
    moment: value => ({ utc: () => ({ format: () => value }) }),
  }
  const noOtherSessions = render('app/views/user/sessions.pug', {
    ...sessionLocals,
    sessions: [],
  }, { [currentSessionTime]: '{{ .CurrentSession }}' }, true)
  const otherSessionRow = '<tr><td>—</td><td>' + otherSessionTime + ' UTC</td></tr>'
  const sessions = render('app/views/user/sessions.pug', {
    ...sessionLocals,
    sessions: [{ ip_address: '—', session_created: otherSessionTime }],
  }, {
    [currentSessionTime]: '{{ .CurrentSession }}',
    [otherSessionRow]: '{{ range .OtherSessions }}<tr><td>—</td><td>{{ . }} UTC</td></tr>{{ end }}',
  }, true)

  const openInSource = 'modules/open-in-overleaf/app/views/'
  const openInDevLocals = {
    title: 'Overleaf API', currentUrl: '/devs', projectDashboardReact: false,
    olBaseUrl: openInOrigin, olDemoZipB64: openInArchive,
  }
  const openInErrorLocals = {
    title: 'Open in Overleaf', currentUrl: '/docs', projectDashboardReact: false, message: openInMessage,
  }
  const openInDevReplacements = {
    [openInOrigin]: '{{ .BaseURL }}', [openInArchive]: '{{ .DemoZIP }}',
  }
  const openInErrorReplacements = { [openInMessage]: '{{ .Message }}' }
  const openInPages = {
    'open-in-devs': render(openInSource + 'devs.pug', openInDevLocals, openInDevReplacements, true),
    'open-in-devs-guest': render(openInSource + 'devs.pug', {
      ...openInDevLocals, ...guestLocals,
    }, openInDevReplacements, true),
    'open-in-error': render(openInSource + 'error.pug', openInErrorLocals, openInErrorReplacements, true),
    'open-in-error-guest': render(openInSource + 'error.pug', {
      ...openInErrorLocals, ...guestLocals,
    }, openInErrorReplacements, true),
    'open-in-confirm': render(openInSource + 'error.pug', {
      ...openInErrorLocals, confirmationToken: openInConfirmation,
    }, { ...openInErrorReplacements, [openInConfirmation]: '{{ .Confirmation }}' }, true),
  }

  const adminSource = 'modules/admin-tools/app/views/'
  const adminLocals = {
    title: 'user_management',
    currentUrl: '/admin/user',
    projectDashboardReact: false,
    hasAdminAccess: () => true,
    hasAdminCapability: () => true,
    adminUsersOptions: adminOptions,
  }
  const adminMarkers = { [adminOptions]: '{{ json .AdminOptions }}' }
  const systemMessage = 'SYNTROFIC_ADMIN_MESSAGE_PLACEHOLDER'
  const messageMarkup = '<ul class="system-messages"><li class="system-message row-spaced">' + systemMessage + '</li></ul>'
  const socketGroupLabel = 'SYNTROFIC_ADMIN_SOCKET_GROUP_PLACEHOLDER'
  const socketDetail = 'SYNTROFIC_ADMIN_SOCKET_DETAIL_PLACEHOLDER'
  const socketMarkup = '<li>' + socketGroupLabel + ' - total : 1<ul><li>' + socketDetail + '</li></ul></li>'
  const admins = {
    'admin-site': render('app/views/admin/index.pug', {
      ...adminLocals, title: 'System Admin', currentUrl: '/admin',
      systemMessages: [{ content: systemMessage }], openSockets: { [socketGroupLabel]: [socketDetail] },
    }, {
      [messageMarkup]: '{{ if .AdminDetail }}<ul class="system-messages">{{ range .AdminDetail }}<li class="system-message row-spaced">{{ .Content }}</li>{{ end }}</ul>{{ end }}',
      [socketMarkup]: '{{ range .AdminOptions }}<li>{{ .Label }} - total : {{ .Total }}' +
        '{{ if .Details }}<ul>{{ range .Details }}<li>{{ . }}</li>{{ end }}</ul>{{ end }}</li>{{ end }}',
    }, true),
    'admin-users': render(adminSource + 'admin-users.pug', {
      ...adminLocals, initialResult: adminResult,
    }, { ...adminMarkers, [adminResult]: '{{ json .AdminResult }}' }, true),
    'admin-user': render(adminSource + 'admin-user.pug', {
      ...adminLocals, adminUser: adminDetail,
    }, { ...adminMarkers, [adminDetail]: '{{ json .AdminDetail }}' }, true),
    'admin-projects': render(adminSource + 'admin-projects.pug', {
      ...adminLocals, currentUrl: '/admin/project',
    }, adminMarkers, true),
    'admin-project': render(adminSource + 'admin-project.pug', {
      ...adminLocals, currentUrl: '/admin/project', adminProject: adminDetail,
    }, { [adminDetail]: '{{ json .AdminDetail }}' }, true),
  }

  const closedLocals = { title: 'maintenance', projectDashboardReact: false }
  const closedPage = render('app/views/general/closed.pug', closedLocals, {}, true)
  const closedGuestPage = render('app/views/general/closed.pug', { ...closedLocals, ...guestLocals, user: null }, {}, true)

  const learnSource = 'modules/learn/app/views/learn.pug'
  const learnLocals = {
    title: 'SYNTROFIC_WIKI_TITLE', pageTitle: 'SYNTROFIC_WIKI_TITLE',
    sidebarHtml: 'SYNTROFIC_WIKI_SIDEBAR', pageHtml: 'SYNTROFIC_WIKI_ARTICLE', currentUrl: '/learn', projectDashboardReact: false,
  }
  const learnMarkers = {
    SYNTROFIC_WIKI_TITLE: '{{ .Article.Title }}', SYNTROFIC_WIKI_SIDEBAR: '{{ .Article.Sidebar }}', SYNTROFIC_WIKI_ARTICLE: '{{ .Article.Body }}',
  }
  const learnPage = render(learnSource, learnLocals, learnMarkers, true)
  const learnGuestPage = render(learnSource, { ...learnLocals, ...guestLocals, user: null }, learnMarkers, true)

  mkdirSync(output, { recursive: true })
  writeFileSync(path.join(output, 'project-list.gohtml'), projectList)
  writeFileSync(path.join(output, 'editor.gohtml'), editor)
  writeFileSync(path.join(output, 'editor-guest.gohtml'), guestEditor)
  writeFileSync(path.join(output, 'project-invite.gohtml'), invite)
  writeFileSync(path.join(output, 'project-invite-guest.gohtml'), guestInvite)
  writeFileSync(path.join(output, 'project-invite-not-valid.gohtml'), invalidInvite)
  writeFileSync(path.join(output, 'token-access.gohtml'), tokenAccess)
  writeFileSync(path.join(output, 'token-access-guest.gohtml'), guestTokenAccess)
  writeFileSync(path.join(output, 'settings.gohtml'), accountSettings)
  writeFileSync(path.join(output, 'sessions.gohtml'), sessions)
  writeFileSync(path.join(output, 'sessions-empty.gohtml'), noOtherSessions)
  writeFileSync(path.join(output, 'template-gallery.gohtml'), templateGallery)
  writeFileSync(path.join(output, 'template-gallery-guest.gohtml'), guestTemplateGallery)
  writeFileSync(path.join(output, 'template-details.gohtml'), templateDetailPage)
  writeFileSync(path.join(output, 'template-details-guest.gohtml'), guestTemplateDetailPage)
  writeFileSync(path.join(output, 'template-open.gohtml'), templateOpen)
  for (const [name, contents] of Object.entries(openInPages)) {
    writeFileSync(path.join(output, name + '.gohtml'), contents)
  }
  for (const [name, contents] of Object.entries(admins)) {
    writeFileSync(path.join(output, name + '.gohtml'), contents)
  }
  writeFileSync(path.join(output, 'closed.gohtml'), closedPage)
  writeFileSync(path.join(output, 'closed-guest.gohtml'), closedGuestPage)
  writeFileSync(path.join(output, 'learn.gohtml'), learnPage)
  writeFileSync(path.join(output, 'learn-guest.gohtml'), learnGuestPage)
}

main().catch(error => {
  console.error(error)
  process.exitCode = 1
})
