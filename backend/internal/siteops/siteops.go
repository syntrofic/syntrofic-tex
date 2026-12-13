package siteops

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"time"
)

type Service struct {
	db *sql.DB
}

func New(db *sql.DB) *Service {
	return &Service{db: db}
}

type Message struct {
	ID      string `json:"_id"`
	Content string `json:"content"`
}

func (s *Service) Messages(ctx context.Context) ([]Message, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT id,content FROM syntrofic_tex.system_messages ORDER BY created_at,id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	messages := []Message{}
	for rows.Next() {
		var message Message
		if err := rows.Scan(&message.ID, &message.Content); err != nil {
			return nil, err
		}
		messages = append(messages, message)
	}
	return messages, rows.Err()
}

func PublishMessage(ctx context.Context, tx *sql.Tx, content string) (Message, error) {
	var random [12]byte
	rand.Read(random[:])
	message := Message{ID: hex.EncodeToString(random[:]), Content: content}
	_, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.system_messages(id,content) VALUES ($1,$2)`, message.ID, message.Content)
	return message, err
}

func ClearMessages(ctx context.Context, tx *sql.Tx) (int64, error) {
	result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.system_messages`)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

type EditorState struct {
	Open                 bool
	DisconnectGeneration int64
}

func (s *Service) EditorState(ctx context.Context) (EditorState, error) {
	var state EditorState
	err := s.db.QueryRowContext(ctx, `
		SELECT editor_open,disconnect_generation FROM syntrofic_tex.site_editor_state WHERE singleton`).
		Scan(&state.Open, &state.DisconnectGeneration)
	return state, err
}

func (s *Service) EditorOpen(ctx context.Context) (bool, error) {
	var open bool
	err := s.db.QueryRowContext(ctx, `
		SELECT editor_open FROM syntrofic_tex.site_editor_state WHERE singleton`).Scan(&open)
	return open, err
}

func SetEditorOpen(ctx context.Context, tx *sql.Tx, open bool) error {
	var saved bool
	return tx.QueryRowContext(ctx, `
		UPDATE syntrofic_tex.site_editor_state SET editor_open=$1 WHERE singleton RETURNING editor_open`, open).Scan(&saved)
}

type Disconnect struct {
	Generation int64
	IssuedAt   time.Time
	Delay      time.Duration
	Remaining  time.Duration
}

// RequestDisconnect increments the generation in the same transaction as the
// command, so admissions and consumers observe a single ordered history.
func RequestDisconnect(ctx context.Context, tx *sql.Tx, delay time.Duration) (Disconnect, error) {
	command := Disconnect{Delay: delay, Remaining: delay}
	err := tx.QueryRowContext(ctx, `
		WITH next_generation AS (
			UPDATE syntrofic_tex.site_editor_state
			   SET disconnect_generation=disconnect_generation+1
			 WHERE singleton RETURNING disconnect_generation
		)
		INSERT INTO syntrofic_tex.site_editor_disconnects(generation,delay_ms)
		SELECT disconnect_generation,$1 FROM next_generation
		RETURNING generation,issued_at`, delay.Milliseconds()).
		Scan(&command.Generation, &command.IssuedAt)
	return command, err
}

func (s *Service) DisconnectsAfter(ctx context.Context, generation int64) ([]Disconnect, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT generation,issued_at,delay_ms,
		       greatest(0, delay_ms - (extract(epoch FROM (clock_timestamp() - issued_at)) * 1000)::bigint)
		  FROM syntrofic_tex.site_editor_disconnects
		 WHERE generation>$1 ORDER BY generation LIMIT 100`, generation)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var commands []Disconnect
	for rows.Next() {
		var item Disconnect
		var delayMS, remainingMS int64
		if err := rows.Scan(&item.Generation, &item.IssuedAt, &delayMS, &remainingMS); err != nil {
			return nil, err
		}
		item.Delay = time.Duration(delayMS) * time.Millisecond
		item.Remaining = time.Duration(remainingMS) * time.Millisecond
		commands = append(commands, item)
	}
	return commands, rows.Err()
}

func (s *Service) RegisterStatus(mux *http.ServeMux) {
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		open, err := s.EditorOpen(r.Context())
		if err != nil {
			http.Error(w, "site status is unavailable", http.StatusServiceUnavailable)
			return
		}
		text := "web is alive (web)"
		if !open {
			text = "web editor is closed (web)"
		}
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, text)
	})
}

// RegisterSystemRoutes mounts /error/client telemetry drain and /system/messages.
func (s *Service) RegisterSystemRoutes(mux *http.ServeMux, userID func(*http.Request) (string, bool)) {
	const maxTelemetryBytes = 64 << 10
	mux.HandleFunc("POST /error/client", func(w http.ResponseWriter, r *http.Request) {
		if _, err := io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxTelemetryBytes)); err != nil {
			http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /system/messages", func(w http.ResponseWriter, r *http.Request) {
		messages := []Message{}
		if s != nil && s.db != nil {
			if _, signedIn := userID(r); signedIn {
				var err error
				messages, err = s.Messages(r.Context())
				if err != nil {
					http.Error(w, "site messages unavailable", http.StatusServiceUnavailable)
					return
				}
			}
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "private, no-store")
		_ = json.NewEncoder(w).Encode(messages)
	})
}
