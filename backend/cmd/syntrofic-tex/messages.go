package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"maps"
	"net/http"
)

type siteMessage struct {
	ID      string `json:"_id"`
	Content string `json:"content"`
}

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
		userFeatures := maps.Clone(features)
		userFeatures["ai"] = ai
		// Features with their own backends become available as those
		// integrations are registered and configured for the instance.
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		_ = json.NewEncoder(w).Encode(userFeatures)
	})
	mux.HandleFunc("GET /system/messages", func(w http.ResponseWriter, r *http.Request) {
		messages := make([]siteMessage, 0)
		_, signedIn := userID(r)
		if signedIn {
			rows, err := db.QueryContext(r.Context(), `
				SELECT id, content FROM syntrofic_tex.system_messages ORDER BY created_at, id`)
			if err != nil {
				http.Error(w, "site messages unavailable", http.StatusServiceUnavailable)
				return
			}
			defer rows.Close()
			for rows.Next() {
				var message siteMessage
				if err := rows.Scan(&message.ID, &message.Content); err != nil {
					http.Error(w, "site messages unavailable", http.StatusServiceUnavailable)
					return
				}
				messages = append(messages, message)
			}
			if rows.Err() != nil {
				http.Error(w, "site messages unavailable", http.StatusServiceUnavailable)
				return
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		_ = json.NewEncoder(w).Encode(messages)
	})
}
