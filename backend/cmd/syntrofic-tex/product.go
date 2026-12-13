package main

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/admin"
	"github.com/syntrofic/syntrofic-tex/backend/internal/blobstore"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collab"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/dropboxsync"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/openin"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projectmcp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/realtime"
	"github.com/syntrofic/syntrofic-tex/backend/internal/references"
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotefiles"
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotesync"
	"github.com/syntrofic/syntrofic-tex/backend/internal/siteops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/templates"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
	"github.com/syntrofic/syntrofic-tex/backend/internal/webpages"
	"github.com/syntrofic/syntrofic-tex/backend/internal/workbench"
)

type productIntegrationClients struct {
	openInFetch     func(context.Context, string, int64) ([]byte, error)
	linkedFileFetch func(context.Context, string, int64) ([]byte, error)
	learnFetch      func(context.Context, string, int64) ([]byte, error)
	references      *http.Client
	dropbox         *http.Client
}

type productApp struct {
	db          *sql.DB
	clients     productIntegrationClients
	connections *httpapp.ConnTracker
	router      *http.ServeMux

	identity        *iam.Service
	siteOperations  *siteops.Service
	userPreferences *iam.PreferencesService
	projectService  *projects.Service
	documents       *collab.Store
	projectGit      *projects.GitProjectBackend
	liveEditor      *realtime.Service
	prefill         *openin.Service

	gitBridgeEnabled bool
	gitTokens        *iam.PATService
	downloadKey      []byte
	referenceService *references.Service
	remoteGitURLs    map[string]string
	dropbox          *dropboxsync.Service
	ai               *workbench.Service
	canUseWorkbench  func(context.Context, string) (bool, error)

	review          *collab.ReviewService
	projectChat     *collab.ChatService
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

func requestUserID(r *http.Request) (string, bool) { return iam.UserID(r.Context()) }
func requestCSRF(r *http.Request) string           { return iam.CSRFToken(r.Context()) }

func newProduct(ctx context.Context, db *sql.DB) (http.Handler, error) {
	return newProductWithClients(ctx, db, productIntegrationClients{})
}

func newProductWithReferencesClient(ctx context.Context, db *sql.DB, referenceClient *http.Client) (http.Handler, error) {
	return newProductWithClients(ctx, db, productIntegrationClients{references: referenceClient})
}

func newProductWithDropboxClient(ctx context.Context, db *sql.DB, client *http.Client) (http.Handler, error) {
	return newProductWithClients(ctx, db, productIntegrationClients{dropbox: client})
}

func newProductWithClients(ctx context.Context, db *sql.DB, clients productIntegrationClients) (http.Handler, error) {
	return buildProduct(ctx, db, clients, false, nil)
}

func newProductWithWorker(ctx context.Context, db *sql.DB, embedWorker bool, logger *slog.Logger) (http.Handler, error) {
	return buildProduct(ctx, db, productIntegrationClients{}, embedWorker, logger)
}

func buildProduct(ctx context.Context, db *sql.DB, clients productIntegrationClients, embedWorker bool, logger *slog.Logger) (http.Handler, error) {
	authConfig := iam.Config{
		Issuer:       os.Getenv("SYNTROFIC_TEX_OIDC_ISSUER"),
		ClientID:     os.Getenv("SYNTROFIC_TEX_OIDC_CLIENT_ID"),
		ClientSecret: os.Getenv("SYNTROFIC_TEX_OIDC_CLIENT_SECRET"),
		RedirectURL:  os.Getenv("SYNTROFIC_TEX_OIDC_REDIRECT_URL"),
	}
	frontendDir := os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR")
	if authConfig == (iam.Config{}) && frontendDir == "" {
		return nil, nil
	}
	if db == nil {
		return nil, errors.New("product routes require SYNTROFIC_TEX_DATABASE_URL")
	}

	workerCtx, cancelWorkers := context.WithCancel(ctx)
	app := &productApp{
		db:               db,
		clients:          clients,
		connections:      httpapp.ConnTrackerFromContext(ctx),
		router:           http.NewServeMux(),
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

func (a *productApp) initCore(ctx context.Context, authConfig iam.Config) error {
	discoveryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	identity, err := iam.New(discoveryCtx, a.db, authConfig)
	if err != nil {
		return fmt.Errorf("configure authentication: %w", err)
	}
	a.identity = identity
	if err := a.identity.ConfigureRoles(os.Getenv("SYNTROFIC_TEX_ADMIN_USER_IDS"), os.Getenv("SYNTROFIC_TEX_TEMPLATE_MANAGER_IDS")); err != nil {
		return fmt.Errorf("configure IAM roles: %w", err)
	}
	a.identity.RegisterCredentialRevoker(dropboxsync.RevokeUserCredentialsTx)
	a.identity.RegisterCredentialRevoker(remotesync.RevokeUserCredentialsTx)
	a.identity.RegisterCredentialRevoker(references.RevokeUserCredentialsTx)
	a.identity.Register(a.router)

	a.siteOperations = siteops.New(a.db)
	a.siteOperations.RegisterStatus(a.router)

	a.userPreferences = iam.NewPreferencesService(a.db)
	a.userPreferences.Register(a.router)

	a.projectService, err = newProjects(a.db)
	if err != nil {
		return err
	}

	a.documents = collab.NewStore(a.db)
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
	a.projectService.Register(a.router, requestUserID)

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
	a.gitTokens = iam.NewPATService(a.db, a.gitBridgeEnabled)
	a.gitTokens.Register(a.router)
	if a.gitBridgeEnabled {
		downloadKey, err := projectmcp.ParseDownloadKey(os.Getenv("SYNTROFIC_TEX_MCP_DOWNLOAD_KEY"))
		if err != nil {
			return fmt.Errorf("configure project MCP downloads: %w", err)
		}
		a.downloadKey = downloadKey
		authenticate := func(ctx context.Context, token string) (string, error) {
			user, err := a.gitTokens.Authenticate(ctx, token)
			if errors.Is(err, iam.ErrInvalidPAT) {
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
		HTTPClient: a.connections.HTTPClient(httpapp.ClientReferences, a.clients.references),
	})
	if err != nil {
		return fmt.Errorf("configure reference integrations: %w", err)
	}
	a.referenceService.Register(a.router)

	remoteGit, err := newRemoteGit(a.db, a.projectGit, a.connections.HTTPClient(httpapp.ClientRemoteGit, nil))
	if err != nil {
		return fmt.Errorf("configure remote Git synchronization: %w", err)
	}
	a.dropbox, err = newDropbox(a.db, a.projectService, a.projectGit, a.connections.HTTPClient(httpapp.ClientDropbox, a.clients.dropbox))
	if err != nil {
		return fmt.Errorf("configure Dropbox: %w", err)
	}

	a.ai, err = newWorkbench(a.db, a.connections.HTTPClient(httpapp.ClientAI, nil))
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
	a.siteOperations.RegisterSystemRoutes(a.router, requestUserID)
	iam.RegisterFeatureRoutes(a.router, a.db, requestUserID, features, a.canUseWorkbench)
	return nil
}

func (a *productApp) initEditorAndCompile() error {
	collab.RegisterDocumentRoutes(a.router, a.documents, a.projectService, requestUserID, a.liveEditor.PublishTrackedChanges)
	a.review = collab.NewReviewService(a.db, a.documents, collab.ReviewEvents{
		PublishReview:  a.liveEditor.PublishReviewEvent,
		LockProject:    a.projectService.LockProjectEvents,
		PublishTracked: a.liveEditor.PublishTrackedChanges,
	})
	a.liveEditor.Register(a.router)
	a.review.Register(a.router)

	a.projectChat = collab.NewChatService(a.db, a.liveEditor.PublishProjectEvent)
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
	mergedManagers := a.identity.MergedTemplateManagerIDs()
	if os.Getenv("SYNTROFIC_TEX_TEMPLATE_MANAGER_IDS") != "" || os.Getenv("SYNTROFIC_TEX_ENABLE_TEMPLATES") == "true" {
		gallery, err := templates.New(a.db, a.projectService, a.compilations.TemplateBuild, a.compilations.RenderTemplatePreviews,
			mergedManagers, os.Getenv("SYNTROFIC_TEX_TEMPLATE_CATEGORIES"))
		if err != nil {
			return fmt.Errorf("configure template gallery: %w", err)
		}
		a.gallery = gallery
		a.gallery.Register(a.router)
	}

	if adminIDs := a.identity.AdminIDsString(); adminIDs != "" {
		profiles := a.projectService.CompileProfiles().Options()
		images := make([]admin.ImageName, 0, len(profiles))
		for _, profile := range profiles {
			images = append(images, admin.ImageName{ImageName: profile.Name, ImageDesc: profile.Description})
		}
		admins, err := admin.New(a.db, admin.Config{
			IDs: adminIDs, AllowOpenAnyProject: os.Getenv("SYNTROFIC_TEX_ADMIN_OPEN_ANY_PROJECT") == "true",
			Projects: a.projectService, Workbench: a.ai, Gallery: a.gallery, History: a.projectHistory, ImageNames: images,
			SiteOperations: a.siteOperations, DisconnectEditors: a.liveEditor.SignalEditorMaintenance,
			SocketGroups: func() []httpapp.ConnGroup { return a.connections.Snapshot(a.liveEditor.ActiveConnections()) },
		})
		if err != nil {
			return fmt.Errorf("configure site administration: %w", err)
		}
		a.admins = admins
		a.admins.Register(a.router)
	}
	return nil
}

func (a *productApp) initWebPages(frontendDir string) error {
	pages, err := webpages.New(frontendDir, func(r *http.Request) (webpages.User, bool) {
		u, ok := iam.CurrentUser(r.Context())
		return webpages.User{
			ID: u.ID, Email: u.Email, FirstName: u.FirstName, LastName: u.LastName,
		}, ok
	}, requestCSRF)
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
			eff, err := iam.FeaturesForUser(ctx, a.db, user, iam.DefaultCompileTimeout)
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
			items, err := a.projectService.ListNotifications(ctx, user)
			if err != nil {
				return "", err
			}
			encoded, err := json.Marshal(items)
			return string(encoded), err
		},
		WorkbenchAccess: a.canUseWorkbench,
		SymbolPalette: func(ctx context.Context, user string) (bool, error) {
			eff, err := iam.FeaturesForUser(ctx, a.db, user, iam.DefaultCompileTimeout)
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
		return iam.CSRFToken(r.Context())
	}
	webRoutes := a.siteOperations.Guard(httpapp.ProtectSessionWrites(browserCSRF, a.router), a.identity.CallbackPath(), a.maintenancePage)
	browser := a.identity.Middleware(a.projectService.GuestMiddleware(webRoutes))
	if !a.gitBridgeEnabled {
		return browser
	}
	public := http.NewServeMux()
	public.Handle("/", browser)
	mcpConfig := projectmcp.Config{
		PublicURL:  os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"),
		DownloadKey: a.downloadKey,
		EditorOpen: a.siteOperations.EditorOpen,
		IsAdmin:    a.identity.IsAdmin,
		Projects:   a.projectService, Documents: a.documents, Review: a.review, History: a.projectHistory,
		Chat: a.projectChat, Compile: a.compilations,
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

func configuredCompileProfiles() (texprofiles.Catalog, error) {
	catalog, err := texprofiles.Parse(
		os.Getenv("SYNTROFIC_TEX_TEXLIVE_PROFILES"), os.Getenv("SYNTROFIC_TEX_TEXLIVE_DEFAULT"),
		os.Getenv("SYNTROFIC_TEX_PNG2PDF_IMAGE"), os.Getenv("SYNTROFIC_TEX_PNG2PDF_MIN_BYTES"),
	)
	if err != nil {
		return texprofiles.Catalog{}, err
	}
	return catalog.WithCompileTimeout(os.Getenv("SYNTROFIC_TEX_COMPILE_TIMEOUT_SECONDS"))
}

func startProjectTrashMaintenance(ctx context.Context, wg *sync.WaitGroup, projectService *projects.Service) error {
	var retention time.Duration
	if value := os.Getenv("SYNTROFIC_TEX_PROJECT_RETENTION_DAYS"); value != "" {
		const day = 24 * time.Hour
		days, err := strconv.ParseInt(value, 10, 64)
		if err != nil || days < 0 || days > math.MaxInt64/int64(day) {
			return errors.New("SYNTROFIC_TEX_PROJECT_RETENTION_DAYS must be a valid nonnegative number of days")
		}
		retention = time.Duration(days) * day
	}
	wg.Add(1)
	go func() {
		defer wg.Done()
		projectService.RunTrashMaintenance(ctx, retention, slog.Default())
	}()
	return nil
}

func registerAdminPages(router *http.ServeMux, pages *webpages.Service, admins *admin.Service) error {
	return pages.RegisterAdminPages(router, admins.IsAdmin,
		func(ctx context.Context, view, id string, query url.Values) (webpages.AdminView, error) {
			var page webpages.AdminView
			var err error
			switch view {
			case "admin-site":
				var site admin.SiteView
				site, err = admins.SitePage(ctx)
				page.Detail, page.Options = site.Messages, site.SocketGroups
			case "admin-users":
				page.Result, page.Options, err = admins.UsersPage(ctx, query)
			case "admin-user":
				var user admin.UserDetailsPage
				user, err = admins.UserPage(ctx, id)
				page.Detail = user
				page.Options = admin.UsersOptions{
					SessionUserID: user.SessionUserID, CasdoorManaged: true, ProjectAdminRestricted: !admins.AllowOpenAnyProject(),
					CanPurgeProjects: true,
				}
			case "admin-projects":
				page.Options, err = admins.ProjectsPage(ctx)
			case "admin-project":
				page.Detail, err = admins.ProjectPage(ctx, id)
			}
			if errors.Is(err, admin.ErrNotFound) {
				return webpages.AdminView{}, fs.ErrNotExist
			}
			return page, err
		})
}

func registerLearnPages(router *http.ServeMux, pages *webpages.Service, fetch func(context.Context, string, int64) ([]byte, error)) error {
	if os.Getenv("SYNTROFIC_TEX_ENABLE_LEARN") != "true" {
		return nil
	}
	var age time.Duration
	if value := os.Getenv("SYNTROFIC_TEX_LEARN_CACHE_AGE"); value != "" {
		var err error
		age, err = time.ParseDuration(value)
		if err != nil || age <= 0 {
			return fmt.Errorf("SYNTROFIC_TEX_LEARN_CACHE_AGE must be a positive duration")
		}
	}
	wiki, err := webpages.NewLearnWiki(webpages.LearnConfig{
		BaseURL: os.Getenv("SYNTROFIC_TEX_LEARN_URL"), CacheDir: os.Getenv("SYNTROFIC_TEX_LEARN_CACHE_DIR"),
		CacheAge: age, Fetch: fetch,
	})
	if err != nil {
		return err
	}
	return pages.RegisterLearn(router, wiki)
}

func newWorkbench(db *sql.DB, client *http.Client) (*workbench.Service, error) {
	var maxSteps int
	var webSearchResults int
	var tokenQuota int64
	var err error
	if steps := os.Getenv("SYNTROFIC_TEX_AI_MAX_STEPS"); steps != "" {
		maxSteps, err = strconv.Atoi(steps)
		if err != nil || maxSteps <= 0 {
			return nil, errors.New("SYNTROFIC_TEX_AI_MAX_STEPS must be a positive integer")
		}
	}
	if results := os.Getenv("SYNTROFIC_TEX_AI_WEB_SEARCH_MAX_RESULTS"); results != "" {
		webSearchResults, err = strconv.Atoi(results)
		if err != nil || webSearchResults <= 0 {
			return nil, errors.New("SYNTROFIC_TEX_AI_WEB_SEARCH_MAX_RESULTS must be a positive integer")
		}
	}
	if quota := os.Getenv("SYNTROFIC_TEX_AI_TOKEN_QUOTA"); quota != "" {
		tokenQuota, err = strconv.ParseInt(quota, 10, 64)
		if err != nil || tokenQuota < 0 {
			return nil, errors.New("SYNTROFIC_TEX_AI_TOKEN_QUOTA must be a nonnegative integer")
		}
	}
	return workbench.New(db, workbench.Config{
		Enabled:          os.Getenv("SYNTROFIC_TEX_AI_ENABLED") == "true",
		BaseURL:          os.Getenv("SYNTROFIC_TEX_AI_BASE_URL"),
		APIKey:           os.Getenv("SYNTROFIC_TEX_AI_API_KEY"),
		Model:            os.Getenv("SYNTROFIC_TEX_AI_MODEL"),
		ImageModel:       os.Getenv("SYNTROFIC_TEX_AI_IMAGE_MODEL"),
		PDFModel:         os.Getenv("SYNTROFIC_TEX_AI_PDF_MODEL"),
		APIMode:          os.Getenv("SYNTROFIC_TEX_AI_API_MODE"),
		ProxyURL:         os.Getenv("SYNTROFIC_TEX_AI_PROXY_URL"),
		HTTPClient:       client,
		MaxSteps:         maxSteps,
		TokenQuota:       tokenQuota,
		TokenQuotaPeriod: os.Getenv("SYNTROFIC_TEX_AI_TOKEN_QUOTA_PERIOD"),
		WebSearchURL:     os.Getenv("SYNTROFIC_TEX_AI_WEB_SEARCH_URL"),
		WebSearchKey:     os.Getenv("SYNTROFIC_TEX_AI_WEB_SEARCH_KEY"),
		WebSearchDepth:   os.Getenv("SYNTROFIC_TEX_AI_WEB_SEARCH_DEPTH"),
		WebSearchResults: webSearchResults,
		DocsMCPURL:       os.Getenv("SYNTROFIC_TEX_AI_DOCS_MCP_URL"),
		WebFetchProxyURL: os.Getenv("SYNTROFIC_TEX_AI_WEB_FETCH_PROXY_URL"),
	})
}

func newRemoteGit(db *sql.DB, backend *projects.GitProjectBackend, client *http.Client) (*remotesync.Service, error) {
	providers := make([]remotesync.ProviderConfig, 0, 3)
	for _, name := range []string{remotesync.GitHub, remotesync.GitLab, remotesync.Gitea} {
		prefix := "SYNTROFIC_TEX_" + strings.ToUpper(name) + "_SYNC_"
		clientID, secret := os.Getenv(prefix+"CLIENT_ID"), os.Getenv(prefix+"CLIENT_SECRET")
		if clientID == "" && secret == "" {
			continue
		}
		providers = append(providers, remotesync.ProviderConfig{
			Name: name, ClientID: clientID, ClientSecret: secret,
			WebURL:            os.Getenv(prefix + "WEB_URL"),
			APIURL:            os.Getenv(prefix + "API_URL"),
			AllowInsecureHTTP: os.Getenv(prefix+"ALLOW_INSECURE_HTTP") == "true",
			ProxyURL:          os.Getenv(prefix + "PROXY_URL"),
		})
	}
	if len(providers) == 0 {
		return nil, nil
	}
	cache := os.Getenv("SYNTROFIC_TEX_REMOTE_GIT_DIR")
	if bridge := os.Getenv("SYNTROFIC_TEX_GIT_BRIDGE_DIR"); cache == "" && bridge != "" {
		cache = filepath.Join(bridge, "remotes")
	}
	key, err := base64.RawURLEncoding.DecodeString(os.Getenv("SYNTROFIC_TEX_REMOTE_GIT_KEY"))
	if err != nil {
		return nil, fmt.Errorf("decode the remote Git token encryption key")
	}
	return remotesync.New(db, backend, remotesync.Config{
		PublicURL: os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"), CacheDir: cache, TokenKey: key, Providers: providers, HTTPClient: client,
	})
}

func newDropbox(db *sql.DB, projectService *projects.Service, backend *projects.GitProjectBackend, client *http.Client) (*dropboxsync.Service, error) {
	return dropboxsync.New(db, projectService, backend, dropboxsync.Config{
		PublicURL:     os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"),
		AppKey:        os.Getenv("SYNTROFIC_TEX_DROPBOX_APP_KEY"),
		AppSecret:     os.Getenv("SYNTROFIC_TEX_DROPBOX_APP_SECRET"),
		AppName:       os.Getenv("SYNTROFIC_TEX_DROPBOX_APP_NAME"),
		EncryptionKey: os.Getenv("SYNTROFIC_TEX_DROPBOX_ENCRYPTION_KEY"),
		HTTPClient:    client,
	})
}
