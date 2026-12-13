package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/admin"
	"github.com/syntrofic/syntrofic-tex/backend/internal/annotations"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/blobstore"
	"github.com/syntrofic/syntrofic-tex/backend/internal/chat"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/connstats"
	"github.com/syntrofic/syntrofic-tex/backend/internal/dropboxsync"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitaccess"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/notifications"
	"github.com/syntrofic/syntrofic-tex/backend/internal/openin"
	"github.com/syntrofic/syntrofic-tex/backend/internal/preferences"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projectmcp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/realtime"
	"github.com/syntrofic/syntrofic-tex/backend/internal/references"
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotefiles"
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotesync"
	"github.com/syntrofic/syntrofic-tex/backend/internal/siteops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/templates"
	"github.com/syntrofic/syntrofic-tex/backend/internal/webpages"
	"github.com/syntrofic/syntrofic-tex/backend/internal/workbench"
)

type productApp struct {
	db          *sql.DB
	clients     productIntegrationClients
	connections *connstats.Tracker
	router      *http.ServeMux
	userID      func(*http.Request) (string, bool)
	csrf        func(*http.Request) string

	identity            *auth.Service
	siteOperations      *siteops.Service
	userPreferences     *preferences.Service
	projectService      *projects.Service
	notificationService *notifications.Service
	documents           *collaboration.Store
	projectGit          *projects.GitProjectBackend
	liveEditor          *realtime.Service
	prefill             *openin.Service

	gitBridgeEnabled bool
	gitTokens        *gitaccess.Service
	downloadKey      []byte
	referenceService *references.Service
	remoteGitURLs    map[string]string
	dropbox          *dropboxsync.Service
	ai               *workbench.Service
	canUseWorkbench  func(context.Context, string) (bool, error)

	review          *annotations.Service
	projectChat     *chat.Service
	projectHistory  *history.Service
	compilations    *compilejobs.Service
	gallery         *templates.Service
	admins          *admin.Service
	maintenancePage http.Handler

	workerCtx     context.Context
	cancelWorkers context.CancelFunc
	workerWG      sync.WaitGroup
}

type productHandler struct {
	http.Handler
	close func() error
}

func (h productHandler) Close() error {
	if h.close == nil {
		return nil
	}
	return h.close()
}

func newProduct(ctx context.Context, db *sql.DB) (http.Handler, error) {
	return newProductWithReferencesClient(ctx, db, nil)
}

func newProductWithReferencesClient(ctx context.Context, db *sql.DB, referenceClient *http.Client) (http.Handler, error) {
	return newProductWithClients(ctx, db, productIntegrationClients{references: referenceClient})
}

func newProductWithClients(ctx context.Context, db *sql.DB, clients productIntegrationClients) (http.Handler, error) {
	return buildProduct(ctx, db, clients, false, nil)
}

func newProductWithWorker(ctx context.Context, db *sql.DB, embedWorker bool, logger *slog.Logger) (http.Handler, error) {
	return buildProduct(ctx, db, productIntegrationClients{}, embedWorker, logger)
}

func buildProduct(ctx context.Context, db *sql.DB, clients productIntegrationClients, embedWorker bool, logger *slog.Logger) (http.Handler, error) {
	authConfig := auth.Config{
		Issuer:       os.Getenv("SYNTROFIC_TEX_OIDC_ISSUER"),
		ClientID:     os.Getenv("SYNTROFIC_TEX_OIDC_CLIENT_ID"),
		ClientSecret: os.Getenv("SYNTROFIC_TEX_OIDC_CLIENT_SECRET"),
		RedirectURL:  os.Getenv("SYNTROFIC_TEX_OIDC_REDIRECT_URL"),
	}
	frontendDir := os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR")
	if authConfig == (auth.Config{}) && frontendDir == "" {
		return nil, nil
	}
	if db == nil {
		return nil, errors.New("product routes require SYNTROFIC_TEX_DATABASE_URL")
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	app := &productApp{
		db:               db,
		clients:          clients,
		connections:      connstats.FromContext(ctx),
		router:           http.NewServeMux(),
		userID:           func(r *http.Request) (string, bool) { return auth.UserID(r.Context()) },
		csrf:             func(r *http.Request) string { return auth.CSRFToken(r.Context()) },
		gitBridgeEnabled: os.Getenv("SYNTROFIC_TEX_ENABLE_GIT_BRIDGE") == "true",
		workerCtx:        workerCtx,
		cancelWorkers:    cancelWorkers,
	}
	started := false
	defer func() {
		if !started {
			_ = app.Close()
		}
	}()

	if err := app.initCore(ctx, authConfig); err != nil {
		return nil, err
	}
	if err := app.initIntegrations(); err != nil {
		return nil, err
	}
	if err := app.initEditorAndCompile(); err != nil {
		return nil, err
	}
	if err := app.initAdminAndTemplates(); err != nil {
		return nil, err
	}
	if frontendDir != "" {
		if err := app.initWebPages(frontendDir); err != nil {
			return nil, err
		}
	}
	if err := app.startBackgroundWorkers(); err != nil {
		return nil, err
	}
	if embedWorker {
		if err := app.startEmbeddedWorker(logger); err != nil {
			return nil, err
		}
	}
	started = true
	return productHandler{Handler: app.buildHandler(), close: app.Close}, nil
}

func (a *productApp) initCore(ctx context.Context, authConfig auth.Config) error {
	discoveryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	identity, err := auth.New(discoveryCtx, a.db, authConfig)
	if err != nil {
		return fmt.Errorf("configure authentication: %w", err)
	}
	a.identity = identity
	a.identity.Register(a.router)

	a.siteOperations = siteops.New(a.db)
	a.siteOperations.RegisterStatus(a.router)

	a.userPreferences = preferences.New(a.db)
	a.userPreferences.Register(a.router)

	a.projectService, err = newProjects(a.db)
	if err != nil {
		return err
	}
	a.notificationService = notifications.New(a.db)
	a.notificationService.Register(a.router)
	a.projectService.SetNotifier(a.notificationService.Create)

	a.documents = collaboration.NewStore(a.db)
	a.projectGit = a.projectService.GitProjectBackend(a.documents.ReplaceGitDocumentInTx)
	a.liveEditor = realtime.New(a.workerCtx, a.projectService, a.documents, a.identity)
	a.projectService.ConfigureTreeEvents(a.liveEditor.PublishProjectEvent)
	a.projectService.ConfigureUploadDocumentWriter(a.documents.ReplaceDocumentInTx)

	mailConfig := projects.InvitationMailConfig{
		SiteURL:  os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"),
		Address:  os.Getenv("SYNTROFIC_TEX_SMTP_ADDRESS"),
		Username: os.Getenv("SYNTROFIC_TEX_SMTP_USERNAME"),
		Password: os.Getenv("SYNTROFIC_TEX_SMTP_PASSWORD"),
		From:     os.Getenv("SYNTROFIC_TEX_SMTP_FROM"),
	}
	if err := a.projectService.ConfigureSharing(os.Getenv("SYNTROFIC_TEX_SHARING_KEY"), mailConfig, a.liveEditor.PublishMembership); err != nil {
		return fmt.Errorf("configure project sharing: %w", err)
	}
	a.projectService.ConfigureGuestSharing(a.identity.SecureCookies(), os.Getenv("SYNTROFIC_TEX_ALLOW_ANONYMOUS_READ_AND_WRITE_SHARING") == "true")
	a.projectService.Register(a.router, a.userID)

	fetchPrefill := a.clients.openInFetch
	if fetchPrefill == nil {
		fetchPrefill = remotefiles.Fetch
	}
	a.prefill, err = openin.New(a.db, a.projectService, openin.Config{
		PublicURL: os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"), Fetch: fetchPrefill,
	})
	if err != nil {
		return fmt.Errorf("configure Open in Overleaf: %w", err)
	}
	a.prefill.Register(a.router)
	return nil
}

func (a *productApp) initIntegrations() error {
	a.gitTokens = gitaccess.New(a.db, a.gitBridgeEnabled)
	a.gitTokens.Register(a.router)
	if a.gitBridgeEnabled {
		downloadKey, err := projectmcp.ParseDownloadKey(os.Getenv("SYNTROFIC_TEX_MCP_DOWNLOAD_KEY"))
		if err != nil {
			return fmt.Errorf("configure project MCP downloads: %w", err)
		}
		a.downloadKey = downloadKey
		authenticate := func(ctx context.Context, token string) (string, error) {
			user, err := a.gitTokens.Authenticate(ctx, token)
			if errors.Is(err, gitaccess.ErrUnauthorized) {
				return "", gitbridge.ErrForbidden
			}
			return user, err
		}
		bridge, err := gitbridge.New(os.Getenv("SYNTROFIC_TEX_GIT_BRIDGE_DIR"), authenticate, a.projectService.GitBridgeBackend(a.documents.ReplaceGitDocumentInTx))
		if err != nil {
			return fmt.Errorf("configure Git bridge: %w", err)
		}
		bridge.Register(a.router)
	}

	var err error
	a.referenceService, err = references.New(a.db, a.projectService, references.Config{
		PublicURL:     os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"),
		EncryptionKey: os.Getenv("SYNTROFIC_TEX_REFERENCES_KEY"),
		Zotero: references.OAuthClient{
			ID: os.Getenv("SYNTROFIC_TEX_ZOTERO_CLIENT_ID"), Secret: os.Getenv("SYNTROFIC_TEX_ZOTERO_CLIENT_SECRET"),
		},
		Mendeley: references.OAuthClient{
			ID: os.Getenv("SYNTROFIC_TEX_MENDELEY_CLIENT_ID"), Secret: os.Getenv("SYNTROFIC_TEX_MENDELEY_CLIENT_SECRET"),
		},
		HTTPClient: a.connections.HTTPClient(connstats.References, a.clients.references),
	})
	if err != nil {
		return fmt.Errorf("configure reference integrations: %w", err)
	}
	a.referenceService.Register(a.router)

	remoteGit, err := newRemoteGit(a.db, a.projectGit, a.connections.HTTPClient(connstats.RemoteGit, nil))
	if err != nil {
		return fmt.Errorf("configure remote Git synchronization: %w", err)
	}
	a.dropbox, err = newDropbox(a.db, a.projectService, a.projectGit, a.connections.HTTPClient(connstats.Dropbox, a.clients.dropbox))
	if err != nil {
		return fmt.Errorf("configure Dropbox: %w", err)
	}
	if a.dropbox != nil {
		a.dropbox.SetNotifier(a.notificationService.Create)
	}

	a.ai, err = newWorkbench(a.db, a.connections.HTTPClient(connstats.AI, nil))
	if err != nil {
		return fmt.Errorf("configure AI workbench: %w", err)
	}
	a.ai.Register(a.router)
	a.ai.RegisterErrorAssistant(a.router, a.projectService.SnapshotForWordCount)
	a.canUseWorkbench = func(ctx context.Context, user string) (bool, error) {
		if !a.ai.Configured() {
			return false, nil
		}
		access, err := a.ai.Access(ctx, user)
		return access.Allowed, err
	}

	features := map[string]bool{
		"ai": false, "githubSync": false, "gitlabSync": false, "giteaSync": false, "dropbox": a.dropbox != nil,
		"zotero": a.referenceService.Enabled(references.Zotero), "mendeley": a.referenceService.Enabled(references.Mendeley),
		"gitBridge": a.gitBridgeEnabled,
	}
	if remoteGit != nil {
		remoteGit.Register(a.router)
		a.remoteGitURLs = make(map[string]string)
		for _, name := range []string{remotesync.GitHub, remotesync.GitLab, remotesync.Gitea} {
			features[name+"Sync"] = remoteGit.Enabled(name)
			a.remoteGitURLs[name] = remoteGit.URL(name)
		}
	} else {
		remotesync.RegisterUnlinkOnly(a.router, a.db, a.projectGit)
	}
	if a.dropbox != nil {
		a.dropbox.Register(a.router)
	} else {
		dropboxsync.RegisterUnlinkOnly(a.router, a.db)
	}
	registerMessages(a.router, a.db, a.userID, features, a.canUseWorkbench)
	return nil
}

func (a *productApp) initEditorAndCompile() error {
	collaboration.Register(a.router, a.documents, a.projectService, a.userID, a.liveEditor.PublishTrackedChanges)
	a.review = annotations.New(a.db, a.liveEditor.PublishReviewEvent)
	a.review.SetTrackedChanges(a.documents, a.projectService.LockProjectEvents, a.liveEditor.PublishTrackedChanges)
	a.liveEditor.SetReview(a.review)
	a.liveEditor.Register(a.router)
	a.review.Register(a.router)

	a.projectChat = chat.New(a.db, a.liveEditor.PublishProjectEvent)
	a.projectChat.Register(a.router)
	a.projectHistory = history.New(a.db, a.projectService, a.liveEditor.PublishProjectEvent)
	a.projectHistory.Register(a.router)

	compilations, err := compilejobs.New(a.db, a.projectService)
	if err != nil {
		return fmt.Errorf("configure compile service: %w", err)
	}
	a.compilations = compilations
	a.compilations.Register(a.router)
	if err := a.referenceService.ConfigureLinkedFiles(os.Getenv("SYNTROFIC_TEX_LINKED_FILE_TYPES"), a.compilations, a.clients.linkedFileFetch); err != nil {
		return fmt.Errorf("configure linked files: %w", err)
	}
	if pandocConversionsEnabled() {
		a.compilations.RegisterDocumentConversions(a.router)
	}
	if pythonRunsEnabled() {
		a.compilations.EnablePython()
		a.compilations.RegisterPython(a.router)
	}
	return nil
}

func (a *productApp) initAdminAndTemplates() error {
	templateManagers := os.Getenv("SYNTROFIC_TEX_TEMPLATE_MANAGER_IDS")
	if templateManagers != "" || os.Getenv("SYNTROFIC_TEX_ENABLE_TEMPLATES") == "true" {
		mergedManagers := strings.TrimSpace(templateManagers + "," + os.Getenv("SYNTROFIC_TEX_ADMIN_USER_IDS"))
		gallery, err := templates.New(a.db, a.projectService, a.compilations.TemplateBuild, a.compilations.RenderTemplatePreviews,
			mergedManagers, os.Getenv("SYNTROFIC_TEX_TEMPLATE_CATEGORIES"))
		if err != nil {
			return fmt.Errorf("configure template gallery: %w", err)
		}
		a.gallery = gallery
		a.gallery.Register(a.router)
	}

	admins, err := newAdmin(a.db, a.projectService, a.ai, a.gallery, a.projectHistory, a.siteOperations, a.liveEditor.SignalEditorMaintenance,
		func() []connstats.Group { return a.connections.Snapshot(a.liveEditor.ActiveConnections()) })
	if err != nil {
		return fmt.Errorf("configure site administration: %w", err)
	}
	if admins != nil {
		a.admins = admins
		a.admins.Register(a.router)
	}
	return nil
}

func (a *productApp) initWebPages(frontendDir string) error {
	pages, err := webpages.New(frontendDir, func(r *http.Request) (webpages.User, bool) {
		u, ok := auth.CurrentUser(r.Context())
		return webpages.User{
			ID: u.ID, Email: u.Email, FirstName: u.FirstName, LastName: u.LastName,
		}, ok
	}, a.csrf)
	if err != nil {
		return fmt.Errorf("configure upstream pages: %w", err)
	}
	opts := webpages.Options{
		PandocConversions: pandocConversionsEnabled(),
		PythonEnabled:     pythonRunsEnabled(),
		GitBridgeEnabled:  a.gitBridgeEnabled,
		GitBridgeAccess: func(ctx context.Context, user string) (bool, error) {
			if !a.gitBridgeEnabled {
				return false, nil
			}
			eff, err := accountfeatures.ForUser(ctx, a.db, user, accountfeatures.DefaultCompileTimeout)
			return eff.GitBridge, err
		},
		PublicURL:         os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"),
		ReferenceAccounts: a.referenceService.Linked,
		LinkedFiles: webpages.LinkedFileFeatures{
			URL:           a.referenceService.LinkedFileEnabled(references.LinkedURL),
			ProjectFile:   a.referenceService.LinkedFileEnabled(references.LinkedProjectFile),
			ProjectOutput: a.referenceService.LinkedFileEnabled(references.LinkedProjectOutput),
		},
		ProjectTags: a.projectService.ListTags,
		Notifications: func(ctx context.Context, user string) (string, error) {
			items, err := a.notificationService.List(ctx, user)
			if err != nil {
				return "", err
			}
			encoded, err := json.Marshal(items)
			return string(encoded), err
		},
		WorkbenchAccess: a.canUseWorkbench,
		SymbolPalette: func(ctx context.Context, user string) (bool, error) {
			eff, err := accountfeatures.ForUser(ctx, a.db, user, accountfeatures.DefaultCompileTimeout)
			return eff.SymbolPalette, err
		},
		RemoteGitURLs: a.remoteGitURLs,
	}
	if a.dropbox != nil {
		opts.DropboxAppName = a.dropbox.AppName()
		opts.DropboxFlash = func(ctx context.Context, user string) (webpages.DropboxFlash, error) {
			flash, err := a.dropbox.TakeFlash(ctx, user)
			return webpages.DropboxFlash{Key: flash.Key, Detail: flash.Detail, Success: flash.Success}, err
		}
	}
	pages.Configure(opts)

	if a.admins != nil {
		if err := registerAdminPages(a.router, pages, a.admins); err != nil {
			return fmt.Errorf("configure original admin pages: %w", err)
		}
	}
	if err := pages.RegisterPreferences(a.router, a.userPreferences.Load); err != nil {
		return fmt.Errorf("configure upstream preferences: %w", err)
	}
	if err := pages.RegisterAccountSessions(a.router, a.identity); err != nil {
		return fmt.Errorf("configure upstream account sessions: %w", err)
	}
	if err := pages.RegisterOpenInOverleaf(a.router, a.prefill); err != nil {
		return fmt.Errorf("configure original project import pages: %w", err)
	}
	if err := registerLearnPages(a.router, pages, a.clients.learnFetch); err != nil {
		return fmt.Errorf("configure original documentation pages: %w", err)
	}
	a.maintenancePage, err = pages.MaintenancePage()
	if err != nil {
		return fmt.Errorf("configure the maintenance page: %w", err)
	}
	pages.Register(a.router)
	if err := pages.RegisterEditor(a.router, a.projectService.OpenProject, a.identity.RecordEditorActivity); err != nil {
		return fmt.Errorf("configure upstream editor: %w", err)
	}
	if err := pages.RegisterInvitations(a.router, a.projectService); err != nil {
		return fmt.Errorf("configure upstream invitation pages: %w", err)
	}
	if a.gallery != nil {
		if err := pages.RegisterTemplates(a.router, a.gallery); err != nil {
			return fmt.Errorf("configure upstream template pages: %w", err)
		}
	}
	return nil
}

func (a *productApp) startBackgroundWorkers() error {
	if err := startProjectTrashMaintenance(a.workerCtx, &a.workerWG, a.projectService); err != nil {
		return err
	}
	if a.dropbox != nil {
		a.workerWG.Add(1)
		go func() {
			defer a.workerWG.Done()
			a.dropbox.Run(a.workerCtx)
		}()
	}
	a.workerWG.Add(1)
	go func() {
		defer a.workerWG.Done()
		a.prefill.Run(a.workerCtx)
	}()
	a.liveEditor.ConfigureMaintenance(a.siteOperations)
	if os.Getenv("SYNTROFIC_TEX_CLUSTER") == "true" {
		a.liveEditor.ConfigureCluster(a.db, os.Getenv("SYNTROFIC_TEX_DATABASE_URL"))
	}
	return nil
}

func (a *productApp) startEmbeddedWorker(logger *slog.Logger) error {
	if pandocConversionsEnabled() {
		a.compilations.EnableDocumentConversions()
	}
	if pythonRunsEnabled() {
		a.compilations.EnablePython()
	}
	selectedExecutor, concurrency, err := openWorkerExecutor(a.workerCtx, a.projectService)
	if err != nil {
		return err
	}
	if logger != nil {
		logger.Info("Go embedded compile worker starting", "concurrency", concurrency)
	}
	a.workerWG.Add(1)
	go func() {
		defer a.workerWG.Done()
		if err := a.compilations.RunWorker(a.workerCtx, selectedExecutor, concurrency); err != nil && a.workerCtx.Err() == nil && logger != nil {
			logger.Error("embedded compile worker failed", "error", err)
		}
	}()
	return nil
}

func (a *productApp) Close() error {
	if a.cancelWorkers != nil {
		a.cancelWorkers()
	}
	a.workerWG.Wait()
	if a.liveEditor != nil {
		a.liveEditor.Wait()
	}
	return nil
}

func (a *productApp) buildHandler() http.Handler {
	browserCSRF := func(r *http.Request) string {
		if r.Method == http.MethodPost && r.URL.Path == "/docs" {
			return "" // The external form stages requests. The resume form checks CSRF itself.
		}
		return a.csrf(r)
	}
	webRoutes := a.siteOperations.Guard(httpapp.ProtectSessionWrites(browserCSRF, a.router), a.identity.CallbackPath(), a.maintenancePage)
	browser := a.identity.Middleware(a.projectService.GuestMiddleware(webRoutes))
	if !a.gitBridgeEnabled {
		return browser
	}
	public := http.NewServeMux()
	public.Handle("/", browser)
	mcpConfig := projectmcp.Config{
		PublicURL: os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"), DownloadKey: a.downloadKey,
		EditorOpen: a.siteOperations.EditorOpen,
		Projects:   a.projectService, Documents: a.documents, Review: a.review, History: a.projectHistory,
		Chat: a.projectChat, Compile: a.compilations,
	}
	if a.admins != nil {
		mcpConfig.IsAdmin = a.admins.IsAdmin
	}
	projectmcp.New(a.db, a.gitTokens, mcpConfig).Register(public)
	return public
}

func newProjects(db *sql.DB) (*projects.Service, error) {
	catalog, err := configuredCompileProfiles()
	if err != nil {
		return nil, fmt.Errorf("configure TeX Live profiles: %w", err)
	}
	service := projects.New(db)
	images, err := blobstore.FromEnv()
	if err != nil {
		return nil, fmt.Errorf("configure private project image storage: %w", err)
	}
	if images != nil {
		service = projects.NewWithImageStore(db, images)
	}
	service.SetCompileProfiles(catalog)
	return service, nil
}
