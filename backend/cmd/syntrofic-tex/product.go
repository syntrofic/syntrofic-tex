package main

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/webpages"
)

func newProduct(ctx context.Context, db *sql.DB) (http.Handler, error) {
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

	discoveryCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	identity, err := auth.New(discoveryCtx, db, authConfig)
	if err != nil {
		return nil, fmt.Errorf("configure authentication: %w", err)
	}

	router := http.NewServeMux()
	identity.Register(router)
	userID := func(r *http.Request) (string, bool) { return auth.UserID(r.Context()) }
	projectService := projects.New(db)
	projectService.Register(router, userID)
	registerMessages(router, db, userID)
	collaboration.Register(router, collaboration.NewStore(db), projectService, userID)

	csrf := func(r *http.Request) string { return auth.CSRFToken(r.Context()) }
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
		pages.Register(router)
	}

	return identity.Middleware(httpapp.ProtectSessionWrites(csrf, router)), nil
}
