package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/siteops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/texprofiles"
)

// The upstream project list polls this route even on sites without messages.
func registerMessages(mux *http.ServeMux, db *sql.DB, userID func(*http.Request) (string, bool),
	features map[string]bool, aiAccess func(context.Context, string) (bool, error)) {
	mux.HandleFunc("POST /error/client", func(w http.ResponseWriter, r *http.Request) {
		// Client diagnostics can contain source and file names. The local
		// service acknowledges the upstream report without retaining its body.
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /editingSession/{projectID}", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusAccepted)
	})
	mux.HandleFunc("GET /user/features", func(w http.ResponseWriter, r *http.Request) {
		user, signedIn := userID(r)
		if !signedIn {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		account, err := accountfeatures.ForUser(r.Context(), db, user, texprofiles.DefaultTimeoutSeconds)
		if err != nil {
			http.Error(w, "user features unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		_ = json.NewEncoder(w).Encode(account)
	})
	mux.HandleFunc("GET /system/features", func(w http.ResponseWriter, r *http.Request) {
		user, signedIn := userID(r)
		if !signedIn {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		ai, err := aiAccess(r.Context(), user)
		if err != nil {
			http.Error(w, "instance settings unavailable", http.StatusServiceUnavailable)
			return
		}
		account, err := accountfeatures.ForUser(r.Context(), db, user, texprofiles.DefaultTimeoutSeconds)
		if err != nil {
			http.Error(w, "instance settings unavailable", http.StatusServiceUnavailable)
			return
		}
		userFeatures := maps.Clone(features)
		userFeatures["ai"] = ai
		userFeatures["githubSync"] = userFeatures["githubSync"] && account.GitHub
		userFeatures["gitlabSync"] = userFeatures["gitlabSync"] && account.GitLab
		userFeatures["giteaSync"] = userFeatures["giteaSync"] && account.Gitea
		userFeatures["dropbox"] = userFeatures["dropbox"] && account.Dropbox
		userFeatures["zotero"] = userFeatures["zotero"] && account.Zotero
		userFeatures["mendeley"] = userFeatures["mendeley"] && account.Mendeley
		userFeatures["gitBridge"] = userFeatures["gitBridge"] && account.GitBridge
		// Features with their own backends become available as those
		// integrations are registered and configured for the instance.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		_ = json.NewEncoder(w).Encode(userFeatures)
	})
	site := siteops.New(db)
	mux.HandleFunc("GET /system/messages", func(w http.ResponseWriter, r *http.Request) {
		messages := []siteops.Message{}
		if _, signedIn := userID(r); signedIn {
			var err error
			messages, err = site.Messages(r.Context())
			if err != nil {
				http.Error(w, "site messages unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		_ = json.NewEncoder(w).Encode(messages)
	})
}
