package main

import (
	"database/sql"
	"encoding/json"
	"net/http"
)

type siteMessage struct {
	ID      string `json:"_id"`
	Content string `json:"content"`
}

// The upstream project list polls this route even on sites without messages.
func registerMessages(mux *http.ServeMux, db *sql.DB, userID func(*http.Request) (string, bool)) {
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
