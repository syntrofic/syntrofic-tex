package annotations

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/anchors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/reviewhistory"
)

const maxMessageBytes = 32 << 10

type access struct {
	project, user, role string
}

type handler func(http.ResponseWriter, *http.Request, *sql.Tx, access) error

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /project/{projectID}/threads", s.handle(false, s.threads))
	mux.HandleFunc("GET /project/{projectID}/ranges", s.handle(false, s.ranges))
	mux.HandleFunc("POST /project/{projectID}/thread/{threadID}/messages", s.handle(true, s.addMessage))
	mux.HandleFunc("POST /project/{projectID}/thread/{threadID}/messages/{messageID}/edit", s.handle(true, s.editMessage))
	mux.HandleFunc("DELETE /project/{projectID}/thread/{threadID}/messages/{messageID}", s.handle(true, s.deleteMessage(false)))
	mux.HandleFunc("DELETE /project/{projectID}/thread/{threadID}/own-messages/{messageID}", s.handle(true, s.deleteMessage(true)))
	mux.HandleFunc("POST /project/{projectID}/doc/{documentID}/thread/{threadID}/resolve", s.handle(true, s.setResolved(true)))
	mux.HandleFunc("POST /project/{projectID}/doc/{documentID}/thread/{threadID}/reopen", s.handle(true, s.setResolved(false)))
	mux.HandleFunc("DELETE /project/{projectID}/doc/{documentID}/thread/{threadID}", s.handle(true, s.deleteThread))
	if s.documents != nil {
		mux.HandleFunc("POST /project/{projectID}/track_changes", s.withProjectEvents(s.handle(true, s.setTrackChanges)))
		mux.HandleFunc("POST /project/{projectID}/doc/{documentID}/changes/accept",
			s.withProjectEvents(s.handle(false, s.resolveChanges(false))))
		mux.HandleFunc("POST /project/{projectID}/doc/{documentID}/changes/reject",
			s.withProjectEvents(s.handle(false, s.resolveChanges(true))))
	}
}

func (s *Service) handle(write bool, next handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller := access{project: r.PathValue("projectID")}
		var ok bool
		if !write && r.Method == http.MethodGet {
			caller.user, ok = auth.ProjectUserID(r.Context(), caller.project)
		} else {
			caller.user, ok = auth.UserID(r.Context())
		}
		if !ok {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		for _, field := range []string{"projectID", "documentID", "threadID", "messageID"} {
			if id := r.PathValue(field); id != "" && !objectid.Valid(id) {
				http.NotFound(w, r)
				return
			}
		}
		ctx := r.Context()
		options := &sql.TxOptions{ReadOnly: !write}
		if !write {
			options.Isolation = sql.LevelRepeatableRead
		}
		tx, err := s.db.BeginTx(ctx, options)
		if err == nil {
			defer tx.Rollback()
			caller.role, err = authorize(ctx, tx, caller.project, caller.user, write)
		}
		if err == nil {
			err = next(w, r, tx, caller)
		}
		switch {
		case err == nil:
		case errors.Is(err, projects.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, projects.ErrForbidden):
			http.Error(w, "review action is unavailable to this role", http.StatusForbidden)
		case errors.Is(err, projects.ErrConflict), errors.Is(err, anchors.ErrRange):
			http.Error(w, "comment selection is unavailable", http.StatusConflict)
		case errors.Is(err, projects.ErrInvalid):
			http.Error(w, "invalid comment request", http.StatusBadRequest)
		case ctx.Err() != nil:
		default:
			slog.ErrorContext(ctx, "review comment request failed", "error", err)
			http.Error(w, "comments unavailable", http.StatusServiceUnavailable)
		}
	}
}

func authorize(ctx context.Context, tx *sql.Tx, project, user string, write bool) (string, error) {
	if write {
		var locked string
		if err := tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.projects WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, project).Scan(&locked); err != nil {
			return "", missing(err)
		}
	}
	query := `SELECT m.role FROM syntrofic_tex.project_members m WHERE m.project_id = $1 AND m.user_id = $2
		AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
		AND NOT EXISTS (SELECT 1 FROM syntrofic_tex.project_legacy_members l WHERE (l.project_id, l.user_id) = (m.project_id, m.user_id))`
	if write {
		query += " FOR SHARE"
	}
	var role string
	if err := tx.QueryRowContext(ctx, query, project, user).Scan(&role); err != nil {
		return "", missing(err)
	}
	if write && role == "readOnly" {
		return "", projects.ErrForbidden
	}
	return role, nil
}

func encode(w http.ResponseWriter, value any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(value)
}

type commentInput struct {
	Content  string         `json:"content"`
	Document string         `json:"documentId,omitempty"`
	Anchor   *anchors.Range `json:"anchor,omitempty"`
}

func readMessage(w http.ResponseWriter, r *http.Request) (commentInput, error) {
	var result commentInput
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2*maxMessageBytes))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&result); err != nil || decoder.Decode(new(any)) != io.EOF || !validMessage(result.Content) ||
		(result.Document != "" && !objectid.Valid(result.Document)) || (result.Document != "") != (result.Anchor != nil) {
		return result, projects.ErrInvalid
	}
	return result, nil
}

func validMessage(content string) bool {
	return len(content) <= maxMessageBytes && strings.TrimSpace(content) != "" && !strings.ContainsRune(content, 0)
}

func (s *Service) emit(ctx context.Context, project, event string, data ...any) {
	if s.publish != nil {
		s.publish(ctx, project, event, data...)
	}
}

func (s *Service) addMessage(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller access) error {
	input, err := readMessage(w, r)
	if err != nil {
		return err
	}
	if err := s.writeMessage(r.Context(), tx, caller, r.PathValue("threadID"), input); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) writeMessage(ctx context.Context, tx *sql.Tx, caller access, id string, input commentInput) error {
	document, creator, err := findThread(ctx, tx, caller.project, id)
	if errors.Is(err, projects.ErrNotFound) {
		if input.Anchor == nil {
			return projects.ErrNotFound
		}
		if err := createThread(ctx, tx, caller, id, input); err != nil {
			return err
		}
		document = input.Document
	} else if err != nil {
		return err
	} else if input.Anchor != nil {
		// A retry for one anchored comment must not create a second message,
		// and another user or a zero-message thread must not silently collide.
		var hasMessages bool
		if err := tx.QueryRowContext(ctx, `
			SELECT EXISTS (
				SELECT 1 FROM syntrofic_tex.review_messages
				WHERE project_id = $1 AND thread_id = $2
			)`, caller.project, id).Scan(&hasMessages); err != nil {
			return err
		}
		if document != input.Document || creator != caller.user || !hasMessages {
			return projects.ErrConflict
		}
		return nil
	}
	person, err := loadUser(ctx, tx, caller.user)
	if err != nil {
		return err
	}
	item := message{ID: newID(), Content: input.Content, UserID: caller.user, User: person}
	var created time.Time
	err = tx.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.review_messages (project_id,thread_id,id,author_id,content)
		VALUES ($1,$2,$3,$4,$5) RETURNING created_at`, caller.project, id, item.ID, caller.user, input.Content).Scan(&created)
	if err != nil {
		return err
	}
	item.Timestamp = created.UnixMilli()
	if input.Anchor != nil {
		if err := reviewhistory.RecordRevision(ctx, tx, caller.project, caller.user); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emit(ctx, caller.project, "new-comment", id, item)
	if input.Anchor != nil {
		s.emit(ctx, caller.project, "syntrofic-comment-anchor", document, id, input.Anchor)
	}
	return nil
}

func createThread(ctx context.Context, tx *sql.Tx, caller access, id string, input commentInput) error {
	state, err := readState(ctx, tx, caller.project, input.Document)
	if err != nil {
		return err
	}
	doc := ygo.NewDoc()
	if err := ygo.ApplyUpdate(doc, state); err != nil {
		return err
	}
	if _, _, err := input.Anchor.Resolve(doc, ygo.NewText(doc, "latex")); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.review_threads (project_id,id,document_id,anchor_start,anchor_end,creator_id)
		VALUES ($1,$2,$3,$4,$5,$6)`, caller.project, id, input.Document, input.Anchor.Start, input.Anchor.End, caller.user)
	return err
}

func findThread(ctx context.Context, tx *sql.Tx, project, thread string) (document, creator string, err error) {
	err = tx.QueryRowContext(ctx, `
		SELECT t.document_id, coalesce(t.creator_id, '') FROM syntrofic_tex.review_threads t
		JOIN syntrofic_tex.project_entries e ON (e.project_id, e.id) = (t.project_id, t.document_id)
		WHERE (t.project_id, t.id) = ($1, $2)`, project, thread).Scan(&document, &creator)
	return document, creator, missing(err)
}

func (s *Service) editMessage(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller access) error {
	input, err := readMessage(w, r)
	if err != nil || input.Anchor != nil {
		return projects.ErrInvalid
	}
	if err := s.updateMessage(r.Context(), tx, caller, r.PathValue("threadID"), r.PathValue("messageID"), input.Content); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) updateMessage(ctx context.Context, tx *sql.Tx, caller access, thread, id, content string) error {
	if _, _, err := findThread(ctx, tx, caller.project, thread); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.review_messages SET content = $5, edited_at = CURRENT_TIMESTAMP
		 WHERE (project_id,thread_id,id,author_id) = ($1,$2,$3,$4)`, caller.project, thread, id, caller.user, content)
	if err := affected(result, err); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emit(ctx, caller.project, "edit-message", thread, id, content)
	return nil
}

func (s *Service) deleteMessage(own bool) handler {
	return func(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller access) error {
		if err := s.removeMessage(r.Context(), tx, caller, r.PathValue("threadID"), r.PathValue("messageID"), own); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *Service) removeMessage(ctx context.Context, tx *sql.Tx, caller access, thread, id string, own bool) error {
	document, _, err := findThread(ctx, tx, caller.project, thread)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.review_messages
		WHERE (project_id,thread_id,id) = ($1,$2,$3) AND (author_id = $4 OR $5)`,
		caller.project, thread, id, caller.user, !own && caller.role != "review")
	if err := affected(result, err); err != nil {
		return err
	}
	var remaining bool
	if err := tx.QueryRowContext(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM syntrofic_tex.review_messages
			WHERE project_id = $1 AND thread_id = $2
		)`, caller.project, thread).Scan(&remaining); err != nil {
		return err
	}
	if !remaining {
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.review_threads WHERE (project_id,id) = ($1,$2)`,
			caller.project, thread); err != nil {
			return err
		}
		if err := reviewhistory.RecordRevision(ctx, tx, caller.project, caller.user); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emit(ctx, caller.project, "delete-message", thread, id)
	if !remaining {
		s.emit(ctx, caller.project, "delete-thread", thread)
		s.emit(ctx, caller.project, "syntrofic-comment-anchor", document, thread, nil)
	}
	return nil
}

func (s *Service) setResolved(resolved bool) handler {
	return func(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller access) error {
		if err := s.resolveThread(r.Context(), tx, caller, r.PathValue("documentID"), r.PathValue("threadID"), resolved); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *Service) resolveThread(ctx context.Context, tx *sql.Tx, caller access, document, id string, resolved bool) error {
	if err := requireThreadAction(ctx, tx, caller, document, id); err != nil {
		return err
	}
	var resolver *string
	if resolved {
		resolver = &caller.user
	}
	result, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.review_threads
		SET resolved_at = CASE WHEN $3::text IS NULL THEN NULL ELSE CURRENT_TIMESTAMP END, resolver_id = $3
		WHERE (project_id, id) = ($1, $2)`, caller.project, id, resolver)
	if err := affected(result, err); err != nil {
		return err
	}
	person, err := loadUser(ctx, tx, caller.user)
	if err != nil {
		return err
	}
	if err := reviewhistory.RecordRevision(ctx, tx, caller.project, caller.user); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if resolved {
		s.emit(ctx, caller.project, "resolve-thread", id, person)
	} else {
		s.emit(ctx, caller.project, "reopen-thread", id)
	}
	return nil
}

func requireThreadAction(ctx context.Context, tx *sql.Tx, caller access, document, id string) error {
	actual, creator, err := findThread(ctx, tx, caller.project, id)
	if err != nil {
		return err
	}
	if actual != document {
		return projects.ErrNotFound
	}
	if caller.role == "review" && caller.user != creator {
		return projects.ErrForbidden
	}
	return nil
}

func (s *Service) deleteThread(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller access) error {
	if err := s.removeThread(r.Context(), tx, caller, r.PathValue("documentID"), r.PathValue("threadID")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) removeThread(ctx context.Context, tx *sql.Tx, caller access, document, id string) error {
	if err := requireThreadAction(ctx, tx, caller, document, id); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.review_threads WHERE (project_id,id) = ($1,$2)`, caller.project, id)
	if err := affected(result, err); err != nil {
		return err
	}
	if err := reviewhistory.RecordRevision(ctx, tx, caller.project, caller.user); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emit(ctx, caller.project, "delete-thread", id)
	s.emit(ctx, caller.project, "syntrofic-comment-anchor", document, id, nil)
	return nil
}

func affected(result sql.Result, err error) error {
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return projects.ErrNotFound
	}
	return nil
}

func (s *Service) ranges(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller access) error {
	result, err := readDocumentRanges(r.Context(), tx, caller.project)
	if err != nil {
		return err
	}
	encode(w, result)
	return nil
}

func readDocumentRanges(ctx context.Context, tx *sql.Tx, project string) ([]documentRanges, error) {
	annotations, err := readAnnotations(ctx, tx, project, "")
	if err != nil {
		return nil, err
	}
	documents := map[string]struct{}{}
	for _, annotation := range annotations {
		documents[annotation.Document] = struct{}{}
	}
	if err := readTrackedDocuments(ctx, tx, project, documents); err != nil {
		return nil, err
	}
	result := make([]documentRanges, 0, len(documents))
	for _, document := range slices.Sorted(maps.Keys(documents)) {
		ranges, err := resolveRanges(ctx, tx, project, document, nil)
		if err != nil {
			return nil, err
		}
		result = append(result, documentRanges{ID: document, Ranges: ranges})
	}
	return result, nil
}

func (s *Service) threads(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller access) error {
	result, err := readThreadData(r.Context(), tx, caller.project, nil)
	if err != nil {
		return err
	}
	encode(w, result)
	return nil
}

func readThreadData(ctx context.Context, tx *sql.Tx, project string, ids []string) (map[string]*thread, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT t.id, t.resolved_at, coalesce(t.resolver_id,''), coalesce(r.email,''), coalesce(r.first_name,''), coalesce(r.last_name,''),
		       coalesce(m.id,''), coalesce(m.content,''), m.created_at, m.edited_at,
		       coalesce(m.author_id,''), coalesce(u.email,''), coalesce(u.first_name,''), coalesce(u.last_name,'')
		  FROM syntrofic_tex.review_threads t
		  JOIN syntrofic_tex.project_entries e ON (e.project_id,e.id) = (t.project_id,t.document_id)
		  LEFT JOIN syntrofic_tex.review_messages m ON (m.project_id,m.thread_id) = (t.project_id,t.id)
		  LEFT JOIN syntrofic_tex.users r ON r.id = t.resolver_id
		  LEFT JOIN syntrofic_tex.users u ON u.id = m.author_id
		 WHERE t.project_id = $1 AND ($2::text[] IS NULL OR t.id = ANY($2))
		 ORDER BY t.id, m.created_at, m.id`, project, ids)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	result := make(map[string]*thread)
	for rows.Next() {
		var id string
		var created, edited, resolved sql.NullTime
		var resolver collaborator
		var item message
		if err := rows.Scan(&id, &resolved, &resolver.ID, &resolver.Email, &resolver.FirstName, &resolver.LastName,
			&item.ID, &item.Content, &created, &edited, &item.User.ID, &item.User.Email, &item.User.FirstName, &item.User.LastName); err != nil {
			return nil, err
		}
		entry := result[id]
		if entry == nil {
			entry = &thread{Messages: []message{}, Resolved: resolved.Valid, ResolverID: resolver.ID}
			if resolved.Valid {
				entry.ResolvedAt = &resolved.Time
			}
			if resolver.ID != "" {
				entry.ResolvedBy = &resolver
			}
			result[id] = entry
		}
		if item.ID != "" {
			item.UserID, item.Timestamp = item.User.ID, created.Time.UnixMilli()
			if edited.Valid {
				at := edited.Time.UnixMilli()
				item.Edited = &at
			}
			entry.Messages = append(entry.Messages, item)
		}
	}
	return result, rows.Err()
}
