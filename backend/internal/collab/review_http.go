package collab

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Deln0r/ygo"
	"github.com/Deln0r/ygo/persist"
	"github.com/syntrofic/syntrofic-tex/backend/internal/crdt"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const maxReviewMessageBytes = 32 << 10

type reviewAccess struct {
	project, user, role string
	features            iam.EffectiveFeatures
}

type reviewHandler func(http.ResponseWriter, *http.Request, *sql.Tx, reviewAccess) error

// Register mounts HTTP endpoints for comment threads, ranges, and tracked changes.
func (s *ReviewService) Register(mux *http.ServeMux) {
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

func (s *ReviewService) handle(write bool, next reviewHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller := reviewAccess{project: r.PathValue("projectID")}
		var ok bool
		if !write && r.Method == http.MethodGet {
			caller.user, ok = iam.ProjectUserID(r.Context(), caller.project)
		} else {
			caller.user, ok = iam.UserID(r.Context())
		}
		if !ok {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		for _, field := range []string{"projectID", "documentID", "threadID", "messageID"} {
			if id := r.PathValue(field); id != "" && !kernel.ValidObjectID(id) {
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
			caller, err = authorizeReviewTx(ctx, tx, caller.project, caller.user, write)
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
		case errors.Is(err, projects.ErrConflict), errors.Is(err, crdt.ErrRange):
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

func authorizeReviewTx(ctx context.Context, tx *sql.Tx, project, user string, write bool) (reviewAccess, error) {
	action, lock := projects.ActionViewReview, projects.ProjectNoLock
	if write {
		action, lock = projects.ActionWriteReview, projects.ProjectWriteLock
	}
	grant, err := projects.AuthorizeActionTx(ctx, tx, project, user, action, lock)
	if err != nil {
		return reviewAccess{}, err
	}
	return reviewAccess{
		project:  project,
		user:     user,
		role:     grant.Role,
		features: grant.Features,
	}, nil
}

type commentInput struct {
	Content  string      `json:"content"`
	Document string      `json:"documentId,omitempty"`
	Anchor   *crdt.Range `json:"anchor,omitempty"`
}

func readReviewMessage(w http.ResponseWriter, r *http.Request) (commentInput, error) {
	result, err := httpapp.DecodeJSONStrict[commentInput](w, r, 2*maxReviewMessageBytes)
	if err != nil || !validReviewMessage(result.Content) ||
		(result.Document != "" && !kernel.ValidObjectID(result.Document)) || (result.Document != "") != (result.Anchor != nil) {
		return result, projects.ErrInvalid
	}
	return result, nil
}

func validReviewMessage(content string) bool {
	return len(content) <= maxReviewMessageBytes && strings.TrimSpace(content) != "" && !strings.ContainsRune(content, 0)
}

func (s *ReviewService) emit(ctx context.Context, project, event string, data ...any) {
	if s.events.PublishReview != nil {
		s.events.PublishReview(ctx, project, event, data...)
	}
}

func (s *ReviewService) addMessage(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller reviewAccess) error {
	input, err := readReviewMessage(w, r)
	if err != nil {
		return err
	}
	if err := s.writeMessage(r.Context(), tx, caller, r.PathValue("threadID"), input); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *ReviewService) writeMessage(ctx context.Context, tx *sql.Tx, caller reviewAccess, id string, input commentInput) error {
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
	person, err := loadCollaborator(ctx, tx, caller.user)
	if err != nil {
		return err
	}
	item := reviewMessage{ID: kernel.NewObjectID(), Content: input.Content, UserID: caller.user, User: person}
	var created time.Time
	err = tx.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.review_messages (project_id,thread_id,id,author_id,content)
		VALUES ($1,$2,$3,$4,$5) RETURNING created_at`, caller.project, id, item.ID, caller.user, input.Content).Scan(&created)
	if err != nil {
		return err
	}
	item.Timestamp = created.UnixMilli()
	if input.Anchor != nil {
		if err := RecordReviewRevision(ctx, tx, caller.project, caller.user); err != nil {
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

func createThread(ctx context.Context, tx *sql.Tx, caller reviewAccess, id string, input commentInput) error {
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
		SELECT document_id, coalesce(creator_id, '') FROM syntrofic_tex.review_threads
		 WHERE (project_id, id) = ($1, $2)`, project, thread).Scan(&document, &creator)
	if err != nil {
		return "", "", missingErr(err)
	}
	exists, err := projects.HasEntry(ctx, tx, project, document)
	if err != nil {
		return "", "", err
	}
	if !exists {
		return "", "", projects.ErrNotFound
	}
	return document, creator, nil
}

func (s *ReviewService) editMessage(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller reviewAccess) error {
	input, err := readReviewMessage(w, r)
	if err != nil || input.Anchor != nil {
		return projects.ErrInvalid
	}
	if err := s.updateMessage(r.Context(), tx, caller, r.PathValue("threadID"), r.PathValue("messageID"), input.Content); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *ReviewService) updateMessage(ctx context.Context, tx *sql.Tx, caller reviewAccess, thread, id, content string) error {
	if _, _, err := findThread(ctx, tx, caller.project, thread); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.review_messages SET content = $5, edited_at = CURRENT_TIMESTAMP
		 WHERE (project_id,thread_id,id,author_id) = ($1,$2,$3,$4)`, caller.project, thread, id, caller.user, content)
	if err := affectedRows(result, err); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emit(ctx, caller.project, "edit-message", thread, id, content)
	return nil
}

func (s *ReviewService) deleteMessage(own bool) reviewHandler {
	return func(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller reviewAccess) error {
		if err := s.removeMessage(r.Context(), tx, caller, r.PathValue("threadID"), r.PathValue("messageID"), own); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *ReviewService) removeMessage(ctx context.Context, tx *sql.Tx, caller reviewAccess, thread, id string, own bool) error {
	document, _, err := findThread(ctx, tx, caller.project, thread)
	if err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.review_messages
		WHERE (project_id,thread_id,id) = ($1,$2,$3) AND (author_id = $4 OR $5)`,
		caller.project, thread, id, caller.user, !own && caller.role != "review")
	if err := affectedRows(result, err); err != nil {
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
		if err := RecordReviewRevision(ctx, tx, caller.project, caller.user); err != nil {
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

func (s *ReviewService) setResolved(resolved bool) reviewHandler {
	return func(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller reviewAccess) error {
		if err := s.resolveThread(r.Context(), tx, caller, r.PathValue("documentID"), r.PathValue("threadID"), resolved); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *ReviewService) resolveThread(ctx context.Context, tx *sql.Tx, caller reviewAccess, document, id string, resolved bool) error {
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
	if err := affectedRows(result, err); err != nil {
		return err
	}
	person, err := loadCollaborator(ctx, tx, caller.user)
	if err != nil {
		return err
	}
	if err := RecordReviewRevision(ctx, tx, caller.project, caller.user); err != nil {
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

func requireThreadAction(ctx context.Context, tx *sql.Tx, caller reviewAccess, document, id string) error {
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

func (s *ReviewService) deleteThread(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller reviewAccess) error {
	if err := s.removeThread(r.Context(), tx, caller, r.PathValue("documentID"), r.PathValue("threadID")); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *ReviewService) removeThread(ctx context.Context, tx *sql.Tx, caller reviewAccess, document, id string) error {
	if err := requireThreadAction(ctx, tx, caller, document, id); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.review_threads WHERE (project_id,id) = ($1,$2)`, caller.project, id)
	if err := affectedRows(result, err); err != nil {
		return err
	}
	if err := RecordReviewRevision(ctx, tx, caller.project, caller.user); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emit(ctx, caller.project, "delete-thread", id)
	s.emit(ctx, caller.project, "syntrofic-comment-anchor", document, id, nil)
	return nil
}

func affectedRows(result sql.Result, err error) error {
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

func (s *ReviewService) ranges(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller reviewAccess) error {
	result, err := readDocumentRanges(r.Context(), tx, caller.project)
	if err != nil {
		return err
	}
	_ = httpapp.WriteJSON(w, http.StatusOK, result)
	return nil
}

func readDocumentRanges(ctx context.Context, tx *sql.Tx, project string) ([]documentRanges, error) {
	items, err := readAnnotations(ctx, tx, project, "")
	if err != nil {
		return nil, err
	}
	documents := map[string]struct{}{}
	for _, item := range items {
		documents[item.Document] = struct{}{}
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

func (s *ReviewService) threads(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller reviewAccess) error {
	result, err := readThreadData(r.Context(), tx, caller.project, nil)
	if err != nil {
		return err
	}
	_ = httpapp.WriteJSON(w, http.StatusOK, result)
	return nil
}

func readThreadData(ctx context.Context, tx *sql.Tx, project string, ids []string) (map[string]*reviewThread, error) {
	entryIDs, err := projects.ListEntryIDs(ctx, tx, project)
	if err != nil {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT t.id, t.document_id, t.resolved_at, coalesce(t.resolver_id,''),
		       coalesce(m.id,''), coalesce(m.content,''), m.created_at, m.edited_at,
		       coalesce(m.author_id,'')
		  FROM syntrofic_tex.review_threads t
		  LEFT JOIN syntrofic_tex.review_messages m ON (m.project_id,m.thread_id) = (t.project_id,t.id)
		 WHERE t.project_id = $1 AND ($2::text[] IS NULL OR t.id = ANY($2))
		 ORDER BY t.id, m.created_at, m.id`, project, ids)
	if err != nil {
		return nil, err
	}
	type rawRow struct {
		id, docID, resolverID string
		resolvedAt            sql.NullTime
		msgID, content        string
		createdAt, editedAt   sql.NullTime
		authorID              string
	}
	var scanned []rawRow
	userSet := make(map[string]struct{})
	for rows.Next() {
		var r rawRow
		if err := rows.Scan(&r.id, &r.docID, &r.resolvedAt, &r.resolverID,
			&r.msgID, &r.content, &r.createdAt, &r.editedAt, &r.authorID); err != nil {
			_ = rows.Close()
			return nil, err
		}
		if !entryIDs[r.docID] {
			continue
		}
		if r.resolverID != "" {
			userSet[r.resolverID] = struct{}{}
		}
		if r.authorID != "" {
			userSet[r.authorID] = struct{}{}
		}
		scanned = append(scanned, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}

	profiles, err := iam.LookupProfiles(ctx, tx, slices.Sorted(maps.Keys(userSet)))
	if err != nil {
		return nil, err
	}
	result := make(map[string]*reviewThread)
	for _, r := range scanned {
		entry := result[r.id]
		if entry == nil {
			entry = &reviewThread{Messages: []reviewMessage{}, Resolved: r.resolvedAt.Valid, ResolverID: r.resolverID}
			if r.resolvedAt.Valid {
				at := r.resolvedAt.Time
				entry.ResolvedAt = &at
			}
			if r.resolverID != "" {
				c := profileToCollaborator(profiles[r.resolverID])
				if c.ID == "" {
					c.ID = r.resolverID
				}
				entry.ResolvedBy = &c
			}
			result[r.id] = entry
		}
		if r.msgID != "" {
			var author collaborator
			if r.authorID != "" {
				author = profileToCollaborator(profiles[r.authorID])
				if author.ID == "" {
					author.ID = r.authorID
				}
			}
			item := reviewMessage{
				ID:        r.msgID,
				Content:   r.content,
				Timestamp: r.createdAt.Time.UnixMilli(),
				UserID:    author.ID,
				User:      author,
			}
			if r.editedAt.Valid {
				at := r.editedAt.Time.UnixMilli()
				item.Edited = &at
			}
			entry.Messages = append(entry.Messages, item)
		}
	}
	return result, nil
}

func (s *ReviewService) withProjectEvents(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, signedIn := iam.UserID(r.Context()); !signedIn || !kernel.ValidObjectID(r.PathValue("projectID")) || s.events.LockProject == nil {
			next(w, r)
			return
		}
		unlock := s.events.LockProject(r.PathValue("projectID"))
		defer unlock()
		next(w, r)
	}
}

func canTrackEdit(role string) bool {
	return role == "owner" || role == "readAndWrite"
}

func (s *ReviewService) setTrackChanges(w http.ResponseWriter, r *http.Request, tx *sql.Tx, caller reviewAccess) error {
	if !canTrackEdit(caller.role) {
		return projects.ErrForbidden
	}
	input, err := httpapp.DecodeJSONStrict[struct {
		Members map[string]bool `json:"on_for"`
		Guests  *bool           `json:"on_for_guests"`
	}](w, r, 96<<10)
	if err != nil {
		return projects.ErrInvalid
	}
	for member := range input.Members {
		if !kernel.ValidObjectID(member) {
			return projects.ErrInvalid
		}
	}
	ctx := r.Context()
	if !caller.features.TrackChanges {
		current, err := TrackingSettings(ctx, tx, caller.project)
		if err != nil {
			return err
		}
		for member, enabled := range input.Members {
			if enabled && !current[member] {
				return projects.ErrForbidden
			}
		}
		if input.Guests != nil && *input.Guests && !current[trackedGuestsKey] {
			return projects.ErrForbidden
		}
	}
	settings, err := SetTrackingSettings(ctx, tx, caller.project, input.Members, input.Guests)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	s.emit(r.Context(), caller.project, "toggle-track-changes", settings)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *ReviewService) resolveChanges(reject bool) reviewHandler {
	return func(w http.ResponseWriter, r *http.Request, authTx *sql.Tx, caller reviewAccess) error {
		if !canTrackEdit(caller.role) {
			return projects.ErrForbidden
		}
		input, err := httpapp.DecodeJSONStrict[struct {
			IDs []string `json:"change_ids"`
		}](w, r, 96<<10)
		if err != nil {
			return projects.ErrInvalid
		}
		for _, id := range input.IDs {
			if !kernel.ValidObjectID(id) {
				return projects.ErrInvalid
			}
		}
		// ResolveChanges checks the role again under the document's write lock.
		// Release the read transaction so the write can reuse its connection.
		_ = authTx.Rollback()
		if err := s.applyTrackedChanges(r.Context(), caller, r.PathValue("documentID"), input.IDs, reject); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *ReviewService) applyTrackedChanges(ctx context.Context, caller reviewAccess, document string, ids []string, reject bool) error {
	result, err := s.documents.ResolveChanges(ctx, Name(caller.project, document), caller.user, ids, reject)
	if errors.Is(err, persist.ErrUnknownDocument) {
		return projects.ErrNotFound
	}
	if err != nil {
		return err
	}
	if result.TrackedChanged && s.events.PublishTracked != nil {
		s.events.PublishTracked(ctx, caller.project, document, caller.user, result)
	}
	s.emit(ctx, caller.project, "accept-changes", document, ids)
	return nil
}

func readTrackedDocuments(ctx context.Context, tx *sql.Tx, project string, documents map[string]struct{}) error {
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT document_id FROM syntrofic_tex.review_changes WHERE project_id = $1`, project)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		documents[id] = struct{}{}
	}
	return rows.Err()
}
