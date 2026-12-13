package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/annotations"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/chat"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/connstats"
	"github.com/syntrofic/syntrofic-tex/backend/internal/dropboxsync"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitaccess"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/history"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/imagestore"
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
)

func newProduct(ctx context.Context, db *sql.DB) (http.Handler, error) {
	return newProductWithReferencesClient(ctx, db, nil)
}

func newProductWithReferencesClient(ctx context.Context, db *sql.DB, referenceClient *http.Client) (http.Handler, error) {
	return newProductWithClients(ctx, db, productIntegrationClients{references: referenceClient})
}

func newProductWithClients(ctx context.Context, db *sql.DB, clients productIntegrationClients) (http.Handler, error) {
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
	connections := connstats.FromContext(ctx)

	discoveryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	identity, err := auth.New(discoveryCtx, db, authConfig)
	if err != nil {
		return nil, fmt.Errorf("configure authentication: %w", err)
	}

	router := http.NewServeMux()
	identity.Register(router)
	siteOperations := siteops.New(db)
	siteOperations.RegisterStatus(router)
	userPreferences := preferences.New(db)
	userPreferences.Register(router)
	userID := func(r *http.Request) (string, bool) { return auth.UserID(r.Context()) }
	projectService, err := newProjects(db)
	if err != nil {
		return nil, err
	}
	notificationService := notifications.New(db)
	notificationService.Register(router)
	projectService.SetNotifier(notificationService.Create)
	documents := collaboration.NewStore(db)
	projectGit := projectService.GitProjectBackend(documents.ReplaceGitDocumentInTx)
	liveEditor := realtime.New(ctx, projectService, documents, identity)
	projectService.ConfigureTreeEvents(liveEditor.PublishProjectEvent)
	projectService.ConfigureUploadDocumentWriter(documents.ReplaceDocumentInTx)
	mailConfig := projects.InvitationMailConfig{
		SiteURL:  os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"),
		Address:  os.Getenv("SYNTROFIC_TEX_SMTP_ADDRESS"),
		Username: os.Getenv("SYNTROFIC_TEX_SMTP_USERNAME"),
		Password: os.Getenv("SYNTROFIC_TEX_SMTP_PASSWORD"),
		From:     os.Getenv("SYNTROFIC_TEX_SMTP_FROM"),
	}
	if err := projectService.ConfigureSharing(os.Getenv("SYNTROFIC_TEX_SHARING_KEY"), mailConfig, liveEditor.PublishMembership); err != nil {
		return nil, fmt.Errorf("configure project sharing: %w", err)
	}
	projectService.ConfigureGuestSharing(identity.SecureCookies(), os.Getenv("SYNTROFIC_TEX_ALLOW_ANONYMOUS_READ_AND_WRITE_SHARING") == "true")
	projectService.Register(router, userID)
	fetchPrefill := clients.openInFetch
	if fetchPrefill == nil {
		fetchPrefill = remotefiles.Fetch
	}
	prefill, err := openin.New(db, projectService, openin.Config{
		PublicURL: os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"), Fetch: fetchPrefill,
	})
	if err != nil {
		return nil, fmt.Errorf("configure Open in Overleaf: %w", err)
	}
	prefill.Register(router)
	gitBridgeEnabled := os.Getenv("SYNTROFIC_TEX_ENABLE_GIT_BRIDGE") == "true"
	gitTokens := gitaccess.New(db, gitBridgeEnabled)
	gitTokens.Register(router)
	var downloadKey []byte
	if gitBridgeEnabled {
		downloadKey, err = projectmcp.ParseDownloadKey(os.Getenv("SYNTROFIC_TEX_MCP_DOWNLOAD_KEY"))
		if err != nil {
			return nil, fmt.Errorf("configure project MCP downloads: %w", err)
		}
		authenticate := func(ctx context.Context, token string) (string, error) {
			user, err := gitTokens.Authenticate(ctx, token)
			if errors.Is(err, gitaccess.ErrUnauthorized) {
				return "", gitbridge.ErrForbidden
			}
			return user, err
		}
		bridge, err := gitbridge.New(os.Getenv("SYNTROFIC_TEX_GIT_BRIDGE_DIR"),
			authenticate, projectGit)
		if err != nil {
			return nil, fmt.Errorf("configure Git bridge: %w", err)
		}
		bridge.Register(router)
	}
	referenceService, err := references.New(db, projectService, references.Config{
		PublicURL:     os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"),
		EncryptionKey: os.Getenv("SYNTROFIC_TEX_REFERENCES_KEY"),
		Zotero: references.OAuthClient{
			ID: os.Getenv("SYNTROFIC_TEX_ZOTERO_CLIENT_ID"), Secret: os.Getenv("SYNTROFIC_TEX_ZOTERO_CLIENT_SECRET"),
		},
		Mendeley: references.OAuthClient{
			ID: os.Getenv("SYNTROFIC_TEX_MENDELEY_CLIENT_ID"), Secret: os.Getenv("SYNTROFIC_TEX_MENDELEY_CLIENT_SECRET"),
		},
		HTTPClient: connections.HTTPClient(connstats.References, clients.references),
	})
	if err != nil {
		return nil, fmt.Errorf("configure reference integrations: %w", err)
	}
	referenceService.Register(router)
	remoteGit, err := newRemoteGit(db, projectGit, connections.HTTPClient(connstats.RemoteGit, nil))
	if err != nil {
		return nil, fmt.Errorf("configure remote Git synchronization: %w", err)
	}
	dropbox, err := newDropbox(db, projectService, projectGit, connections.HTTPClient(connstats.Dropbox, clients.dropbox))
	if err != nil {
		return nil, fmt.Errorf("configure Dropbox: %w", err)
	}
	if dropbox != nil {
		dropbox.SetNotifier(notificationService.Create)
	}
	ai, err := newWorkbench(db, connections.HTTPClient(connstats.AI, nil))
	if err != nil {
		return nil, fmt.Errorf("configure AI workbench: %w", err)
	}
	ai.Register(router)
	registerErrorAssistant(router, db, projectService, ai)
	canUseWorkbench := func(ctx context.Context, user string) (bool, error) {
		if !ai.Configured() {
			return false, nil
		}
		access, err := ai.Access(ctx, user)
		return access.Allowed, err
	}
	features := map[string]bool{
		"ai": false, "githubSync": false, "gitlabSync": false, "giteaSync": false, "dropbox": dropbox != nil,
		"zotero": referenceService.Enabled(references.Zotero), "mendeley": referenceService.Enabled(references.Mendeley),
		"gitBridge": gitBridgeEnabled,
	}
	var remoteGitURLs map[string]string
	if remoteGit != nil {
		remoteGit.Register(router)
		remoteGitURLs = make(map[string]string)
		for _, name := range []string{remotesync.GitHub, remotesync.GitLab, remotesync.Gitea} {
			features[name+"Sync"] = remoteGit.Enabled(name)
			remoteGitURLs[name] = remoteGit.URL(name)
		}
	} else {
		remotesync.RegisterUnlinkOnly(router, db, projectGit)
	}
	if dropbox != nil {
		dropbox.Register(router)
	} else {
		dropboxsync.RegisterUnlinkOnly(router, db)
	}
	registerMessages(router, db, userID, features, canUseWorkbench)
	collaboration.Register(router, documents, projectService, userID)
	review := annotations.New(db, liveEditor.PublishReviewEvent)
	review.SetTrackedChanges(documents, projectService.LockProjectEvents, liveEditor.PublishTrackedChanges)
	liveEditor.SetReview(review)
	liveEditor.Register(router)
	review.Register(router)
	projectChat := chat.New(db, liveEditor.PublishProjectEvent)
	projectChat.Register(router)
	projectHistory := history.New(db, projectService, liveEditor.PublishProjectEvent)
	projectHistory.Register(router)
	compilations, err := compilejobs.New(db, projectService)
	if err != nil {
		return nil, fmt.Errorf("configure compile service: %w", err)
	}
	compilations.Register(router)
	if err := referenceService.ConfigureLinkedFiles(os.Getenv("SYNTROFIC_TEX_LINKED_FILE_TYPES"), compilations, clients.linkedFileFetch); err != nil {
		return nil, fmt.Errorf("configure linked files: %w", err)
	}
	if pandocConversionsEnabled() {
		compilations.RegisterDocumentConversions(router)
	}
	if pythonRunsEnabled() {
		compilations.EnablePython()
		compilations.RegisterPython(router)
	}
	var gallery *templates.Service
	templateManagers := os.Getenv("SYNTROFIC_TEX_TEMPLATE_MANAGER_IDS")
	if templateManagers != "" || os.Getenv("SYNTROFIC_TEX_ENABLE_TEMPLATES") == "true" {
		mergedManagers := strings.TrimSpace(templateManagers + "," + os.Getenv("SYNTROFIC_TEX_ADMIN_USER_IDS"))
		gallery, err = templates.New(db, projectService, compilations.TemplateBuild, compilations.RenderTemplatePreviews,
			mergedManagers, os.Getenv("SYNTROFIC_TEX_TEMPLATE_CATEGORIES"))
		if err != nil {
			return nil, fmt.Errorf("configure template gallery: %w", err)
		}
		gallery.Register(router)
	}

	admins, err := newAdmin(db, projectService, ai, gallery, projectHistory, siteOperations, liveEditor.SignalEditorMaintenance,
		func() []connstats.Group { return connections.Snapshot(liveEditor.ActiveConnections()) })
	if err != nil {
		return nil, fmt.Errorf("configure site administration: %w", err)
	}
	if admins != nil {
		admins.Register(router)
	}
	csrf := func(r *http.Request) string { return auth.CSRFToken(r.Context()) }
	var maintenancePage http.Handler
	if frontendDir != "" {
		pages, err := webpages.New(frontendDir, func(r *http.Request) (webpages.User, bool) {
			u, ok := auth.CurrentUser(r.Context())
			return webpages.User{
				ID: u.ID, Email: u.Email, FirstName: u.FirstName, LastName: u.LastName,
			}, ok
		}, csrf)
		if err != nil {
			return nil, fmt.Errorf("configure upstream pages: %w", err)
		}
		opts := webpages.Options{
			PandocConversions: pandocConversionsEnabled(),
			PythonEnabled:     pythonRunsEnabled(),
			GitBridgeEnabled:  gitBridgeEnabled,
			PublicURL:         os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"),
			ReferenceAccounts: referenceService.Linked,
			LinkedFiles: webpages.LinkedFileFeatures{
				URL:           referenceService.LinkedFileEnabled(references.LinkedURL),
				ProjectFile:   referenceService.LinkedFileEnabled(references.LinkedProjectFile),
				ProjectOutput: referenceService.LinkedFileEnabled(references.LinkedProjectOutput),
			},
			ProjectTags: projectService.ListTags,
			Notifications: func(ctx context.Context, user string) (string, error) {
				items, err := notificationService.List(ctx, user)
				if err != nil {
					return "", err
				}
				encoded, err := json.Marshal(items)
				return string(encoded), err
			},
			WorkbenchAccess: canUseWorkbench,
			SymbolPalette: func(ctx context.Context, user string) (bool, error) {
				eff, err := accountfeatures.ForUser(ctx, db, user, accountfeatures.DefaultCompileTimeout)
				return eff.SymbolPalette, err
			},
			RemoteGitURLs: remoteGitURLs,
		}
		if dropbox != nil {
			opts.DropboxAppName = dropbox.AppName()
			opts.DropboxFlash = func(ctx context.Context, user string) (webpages.DropboxFlash, error) {
				flash, err := dropbox.TakeFlash(ctx, user)
				return webpages.DropboxFlash{Key: flash.Key, Detail: flash.Detail, Success: flash.Success}, err
			}
		}
		pages.Configure(opts)
		if admins != nil {
			if err := registerAdminPages(router, pages, admins); err != nil {
				return nil, fmt.Errorf("configure original admin pages: %w", err)
			}
		}
		if err := pages.RegisterPreferences(router, userPreferences.Load); err != nil {
			return nil, fmt.Errorf("configure upstream preferences: %w", err)
		}
		if err := pages.RegisterAccountSessions(router, identity); err != nil {
			return nil, fmt.Errorf("configure upstream account sessions: %w", err)
		}
		if err := pages.RegisterOpenInOverleaf(router, prefill); err != nil {
			return nil, fmt.Errorf("configure original project import pages: %w", err)
		}
		if err := registerLearnPages(router, pages, clients.learnFetch); err != nil {
			return nil, fmt.Errorf("configure original documentation pages: %w", err)
		}
		maintenancePage, err = pages.MaintenancePage()
		if err != nil {
			return nil, fmt.Errorf("configure the maintenance page: %w", err)
		}
		pages.Register(router)
		if err := pages.RegisterEditor(router, projectService.OpenProject, identity.RecordEditorActivity); err != nil {
			return nil, fmt.Errorf("configure upstream editor: %w", err)
		}
		if err := pages.RegisterInvitations(router, projectService); err != nil {
			return nil, fmt.Errorf("configure upstream invitation pages: %w", err)
		}
		if gallery != nil {
			if err := pages.RegisterTemplates(router, gallery); err != nil {
				return nil, fmt.Errorf("configure upstream template pages: %w", err)
			}
		}
	}

	if err := startProjectTrashMaintenance(ctx, projectService); err != nil {
		return nil, err
	}
	if dropbox != nil {
		go dropbox.Run(ctx)
	}
	go prefill.Run(ctx)
	liveEditor.ConfigureMaintenance(siteOperations)
	liveEditor.ConfigureCluster(db, os.Getenv("SYNTROFIC_TEX_DATABASE_URL"))
	browserCSRF := func(r *http.Request) string {
		if r.Method == http.MethodPost && r.URL.Path == "/docs" {
			return "" // The external form stages requests. The resume form checks CSRF itself.
		}
		return csrf(r)
	}
	webRoutes := siteOperations.Guard(httpapp.ProtectSessionWrites(browserCSRF, router), identity.CallbackPath(), maintenancePage)
	browser := identity.Middleware(projectService.GuestMiddleware(webRoutes))
	if !gitBridgeEnabled {
		return browser, nil
	}
	public := http.NewServeMux()
	public.Handle("/", browser)
	mcpConfig := projectmcp.Config{
		PublicURL: os.Getenv("SYNTROFIC_TEX_PUBLIC_URL"), DownloadKey: downloadKey,
		EditorOpen: siteOperations.EditorOpen,
		Projects:   projectService, Documents: documents, Review: review, History: projectHistory,
		Chat: projectChat, Compile: compilations,
	}
	if admins != nil {
		mcpConfig.IsAdmin = admins.IsAdmin
	}
	projectmcp.New(db, gitTokens, mcpConfig).Register(public)
	return public, nil
}

func newProjects(db *sql.DB) (*projects.Service, error) {
	catalog, err := configuredCompileProfiles()
	if err != nil {
		return nil, fmt.Errorf("configure TeX Live profiles: %w", err)
	}
	service := projects.New(db)
	images, err := imagestore.FromEnv()
	if err != nil {
		return nil, fmt.Errorf("configure private project image storage: %w", err)
	}
	if images != nil {
		service = projects.NewWithImageStore(db, images)
	}
	service.SetCompileProfiles(catalog)
	return service, nil
}
