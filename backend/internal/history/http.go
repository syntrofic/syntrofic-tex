package history

import (
	"archive/zip"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/reviewhistory"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

var hashPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)

func (s *Service) Register(router *http.ServeMux) {
	router.HandleFunc("GET /project/{projectID}/updates", s.read(s.updates))
	router.HandleFunc("GET /project/{projectID}/diff", s.read(s.contentDiff))
	router.HandleFunc("GET /project/{projectID}/doc/{documentID}/diff", s.read(s.contentDiff))
	router.HandleFunc("GET /project/{projectID}/filetree/diff", s.read(s.treeDiff))
	router.HandleFunc("GET /project/{projectID}/latest/history", s.read(s.latest))
	router.HandleFunc("GET /project/{projectID}/changes", s.read(s.changes))
	router.HandleFunc("GET /project/{projectID}/changes/users", s.read(s.authors))
	router.HandleFunc("GET /project/{projectID}/blob/{hash}", s.read(s.blob))
	router.HandleFunc("GET /project/{projectID}/version/{version}/zip", s.read(s.download))
	router.HandleFunc("GET /project/{projectID}/labels", s.read(s.labels))
	router.HandleFunc("POST /project/{projectID}/labels", s.write(s.createLabel))
	router.HandleFunc("DELETE /project/{projectID}/labels/{labelID}", s.write(s.deleteLabel))
	router.HandleFunc("POST /project/{projectID}/restore_file", s.writeWithEvents(s.restoreFile))
	router.HandleFunc("POST /project/{projectID}/revert_file", s.writeWithEvents(s.restoreFile))
	router.HandleFunc("POST /project/{projectID}/revert-project", s.writeWithEvents(s.restoreProject))
}

type requestHandler func(http.ResponseWriter, *http.Request, *sql.Tx, projectAccess) error

func (s *Service) read(handler requestHandler) http.HandlerFunc {
	return s.handle(false, false, handler)
}

func (s *Service) write(handler requestHandler) http.HandlerFunc {
	return s.handle(true, false, handler)
}

func (s *Service) writeWithEvents(handler requestHandler) http.HandlerFunc {
	return s.handle(true, true, handler)
}

func (s *Service) handle(write, lockEvents bool, handler requestHandler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var userID string
		var ok bool
		projectID := r.PathValue("projectID")
		if write {
			userID, ok = iam.UserID(r.Context())
		} else {
			userID, ok = iam.ProjectUserID(r.Context(), projectID)
		}
		if !ok {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		if lockEvents {
			if locker, ok := s.attachments.(interface{ LockProjectEvents(string) func() }); ok && projectID != "" {
				unlock := locker.LockProjectEvents(projectID)
				defer unlock()
			}
		}
		w.Header().Set("Cache-Control", "private, no-store")
		tx, access, err := projectTransaction(r.Context(), s.db, projectID, userID, write)
		if err == nil {
			defer tx.Rollback()
			err = handler(w, r, tx, access)
		}
		switch {
		case err == nil:
		case errors.Is(err, projects.ErrNotFound):
			http.NotFound(w, r)
		case errors.Is(err, projects.ErrInvalid):
			http.Error(w, "invalid history request", http.StatusBadRequest)
		case errors.Is(err, projects.ErrForbidden):
			http.Error(w, "history action is unavailable to this role", http.StatusForbidden)
		case errors.Is(err, projects.ErrConflict):
			http.Error(w, "history path conflicts with a current entry", http.StatusConflict)
		case r.Context().Err() != nil:
		default:
			slog.ErrorContext(r.Context(), "project history request failed", "error", err)
			http.Error(w, "project history unavailable", http.StatusServiceUnavailable)
		}
	}
}

func sendJSON(w http.ResponseWriter, data any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, data any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 8192)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(data); err != nil || decoder.Decode(new(any)) != io.EOF {
		return projects.ErrInvalid
	}
	return nil
}

func parseVersion(input string) (int64, error) {
	value, err := strconv.ParseInt(input, 10, 64)
	if err != nil || value < 0 {
		return 0, projects.ErrInvalid
	}
	return value, nil
}

func getRange(r *http.Request) (inputRange, error) {
	var result inputRange
	query := r.URL.Query()
	from, err := parseVersion(query.Get("from"))
	if err != nil {
		return result, err
	}
	to, err := parseVersion(query.Get("to"))
	if err != nil || from > to {
		return result, projects.ErrInvalid
	}
	result.From, result.To = from, to
	result.Pathname, result.Document = query.Get("pathname"), r.PathValue("documentID")
	return result, nil
}

func (s *Service) updates(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	before, count := access.version, int64(25)
	var err error
	if value := r.URL.Query().Get("before"); value != "" {
		before, err = parseVersion(value)
		if err != nil {
			return err
		}
	}
	if value := r.URL.Query().Get("min_count"); value != "" {
		count, err = parseVersion(value)
		if err != nil || count == 0 {
			return projects.ErrInvalid
		}
	}
	visibleEarliest, err := earliestVisibleVersion(r.Context(), tx, access, false)
	if err != nil {
		return err
	}
	result, err := timeline(r.Context(), tx, access.id, before, int(min(count, 100)))
	if err != nil {
		return err
	}
	if visibleEarliest > 0 {
		trimmed := make([]update, 0, len(result.Updates))
		for _, item := range result.Updates {
			if item.From >= visibleEarliest {
				trimmed = append(trimmed, item)
				continue
			}
			if item.To == visibleEarliest {
				// Include the single boundary teaser entry so the upstream
				// React history sidebar renders its 24-hour cutoff notice.
				trimmed = append(trimmed, item)
			}
			result.Next = nil
			break
		}
		result.Updates = trimmed
	}
	sendJSON(w, result)
	return nil
}

func (s *Service) contentDiff(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	input, err := getRange(r)
	if err != nil {
		return err
	}
	if input.Document == "" && !validPath(input.Pathname) {
		return projects.ErrInvalid
	}
	visibleEarliest, err := earliestVisibleVersion(r.Context(), tx, access, false)
	if err != nil {
		return err
	}
	if input.From < visibleEarliest || input.To < visibleEarliest {
		return projects.ErrForbidden
	}
	result, err := docDiff(r.Context(), tx, access.id, input)
	if err != nil {
		return err
	}
	sendJSON(w, map[string]any{"diff": result})
	return nil
}

func (s *Service) treeDiff(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	input, err := getRange(r)
	if err != nil {
		return err
	}
	visibleEarliest, err := earliestVisibleVersion(r.Context(), tx, access, false)
	if err != nil {
		return err
	}
	if input.From < visibleEarliest || input.To < visibleEarliest {
		return projects.ErrForbidden
	}
	from, err := readSnapshot(r.Context(), tx, access.id, input.From)
	if err != nil {
		return err
	}
	to, err := readSnapshot(r.Context(), tx, access.id, input.To)
	if err != nil {
		return err
	}
	changes, err := treeChanges(r.Context(), tx, access.id, from, to)
	if err != nil {
		return err
	}
	sendJSON(w, map[string]any{"diff": changes})
	return nil
}

func (s *Service) latest(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	snapshot, err := readSnapshot(r.Context(), tx, access.id, access.version)
	if err != nil {
		return err
	}
	reviews, err := reviewhistory.Read(r.Context(), tx, access.id, access.version, "")
	if err != nil {
		return err
	}
	files := make(map[string]any)
	for pathname, item := range snapshot.byPath {
		if item.kind == "folder" {
			continue
		}
		raw, err := s.rawFile(r.Context(), tx, access.id, snapshot, item, reviews[item.id])
		if err != nil {
			return err
		}
		files[pathname] = raw
	}
	sendJSON(w, map[string]any{"chunk": map[string]any{
		"startVersion": snapshot.version,
		"history": map[string]any{
			"snapshot": map[string]any{"files": files, "timestamp": timestamp(snapshot.changed)},
			"changes":  []any{},
		},
	}})
	return nil
}

func (s *Service) changes(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	var earliest int64
	if err := tx.QueryRowContext(r.Context(), `
		SELECT min(version) FROM syntrofic_tex.history_revisions WHERE project_id = $1`, access.id).Scan(&earliest); err != nil {
		return err
	}
	visibleEarliest, err := earliestVisibleVersion(r.Context(), tx, access, false)
	if err != nil {
		return err
	}
	from := max(earliest, visibleEarliest)
	if value := r.URL.Query().Get("since"); value != "" {
		var err error
		from, err = parseVersion(value)
		if err != nil {
			return err
		}
		if from < earliest {
			return projects.ErrNotFound
		}
		if from < visibleEarliest {
			return projects.ErrForbidden
		}
	}
	result, err := s.changesAfter(r.Context(), tx, access, from, 50)
	if err != nil {
		return err
	}
	if r.URL.Query().Get("paginated") == "true" {
		sendJSON(w, result)
		return nil
	}
	const maxUnpaginatedChanges = 500
	all := result.Changes
	for result.HasMore && len(all) < maxUnpaginatedChanges {
		from = result.nextFrom
		batchLimit := min(50, maxUnpaginatedChanges-len(all))
		result, err = s.changesAfter(r.Context(), tx, access, from, batchLimit)
		if err != nil {
			return err
		}
		all = append(all, result.Changes...)
	}
	sendJSON(w, all)
	return nil
}

func (s *Service) authors(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	rows, err := tx.QueryContext(r.Context(), `
		SELECT author_id FROM (
		    SELECT author_id FROM syntrofic_tex.history_revisions WHERE project_id = $1
		    UNION
		    SELECT author_id FROM syntrofic_tex.legacy_history_authors WHERE project_id = $1
		) project_user
		WHERE author_id IS NOT NULL`, access.id)
	if err != nil {
		return err
	}
	var authorIDs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return err
		}
		authorIDs = append(authorIDs, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	memberIDs, err := projects.ListProjectMemberIDs(r.Context(), tx, access.id)
	if err != nil {
		return err
	}
	authorIDs = append(authorIDs, memberIDs...)
	slices.Sort(authorIDs)
	authorIDs = slices.Compact(authorIDs)
	profiles, err := iam.LookupProfiles(r.Context(), tx, authorIDs)
	if err != nil {
		return err
	}
	result := make([]user, 0, len(authorIDs))
	for _, id := range authorIDs {
		profile, ok := profiles[id]
		if !ok {
			continue
		}
		result = append(result, user{
			ID:        profile.ID,
			Email:     profile.Email,
			FirstName: profile.FirstName,
			LastName:  profile.LastName,
		})
	}
	sendJSON(w, result)
	return nil
}

func (s *Service) blob(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	hash := r.PathValue("hash")
	if !hashPattern.MatchString(hash) {
		return projects.ErrNotFound
	}
	visibleEarliest, err := earliestVisibleVersion(r.Context(), tx, access, false)
	if err != nil {
		return err
	}
	item, err := findBlob(r.Context(), tx, access.id, hash, visibleEarliest)
	if err != nil {
		return err
	}
	data, err := s.fileBytes(r.Context(), tx, access.id, item)
	if err != nil {
		return err
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, item.name, item.created, bytes.NewReader(data))
	return nil
}

func findBlob(ctx context.Context, tx *sql.Tx, project, hash string, visibleEarliest int64) (entry, error) {
	var item entry
	err := tx.QueryRowContext(ctx, `
		SELECT entry_id, name, kind, asset, git_hash, coalesce(image_object_id, ''), content, since_version, created_at
		  FROM syntrofic_tex.history_entries
		 WHERE project_id = $1 AND git_hash = $2
		   AND (until_version IS NULL OR until_version > $3)
		 ORDER BY since_version DESC LIMIT 1`, project, hash, visibleEarliest).
		Scan(&item.id, &item.name, &item.kind, &item.asset, &item.hash, &item.imageObject, &item.data, &item.since, &item.created)
	if !errors.Is(err, sql.ErrNoRows) {
		return item, err
	}
	// Built-ins do not have attachment rows.
	if hash != "5b889ef3cf71c83a4c027c4e4dc3d1a106b27809" {
		return item, projects.ErrNotFound
	}
	err = tx.QueryRowContext(ctx, `
		SELECT name, kind, asset, created_at FROM syntrofic_tex.history_entries
		 WHERE project_id = $1 AND asset = 'example-project-sp/frog.jpg'
		   AND (until_version IS NULL OR until_version > $2)
		 LIMIT 1`, project, visibleEarliest).
		Scan(&item.name, &item.kind, &item.asset, &item.created)
	return item, normalizeMissing(err)
}

func (s *Service) download(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	version, err := parseVersion(r.PathValue("version"))
	if err != nil {
		return err
	}
	visibleEarliest, err := earliestVisibleVersion(r.Context(), tx, access, false)
	if err != nil {
		return err
	}
	if version < visibleEarliest {
		return projects.ErrForbidden
	}
	snapshot, err := readSnapshot(r.Context(), tx, access.id, version)
	if err != nil {
		return err
	}
	file, err := os.CreateTemp("", "syntrofic-tex-history-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	defer file.Close()
	archive := zip.NewWriter(file)
	for _, pathname := range slices.Sorted(maps.Keys(snapshot.byPath)) {
		if pathname == "" {
			continue
		}
		item := snapshot.byPath[pathname]
		if item.kind == "folder" {
			if _, err := archive.Create(pathname + "/"); err != nil {
				return err
			}
			continue
		}
		data, err := s.fileBytes(r.Context(), tx, access.id, item)
		if err != nil {
			return err
		}
		file, err := archive.Create(pathname)
		if err != nil {
			return err
		}
		if _, err := file.Write(data); err != nil {
			return err
		}
	}
	if err := archive.Close(); err != nil {
		return err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	filename := strings.ReplaceAll(path.Base(access.name), "\\", "-") + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	http.ServeContent(w, r, filename, snapshot.changed, file)
	return nil
}

func (s *Service) labels(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	result, err := readLabels(r.Context(), tx, access.id)
	if err != nil {
		return err
	}
	sendJSON(w, result)
	return nil
}

func (s *Service) createLabel(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	if !canReview(access.role) {
		return projects.ErrForbidden
	}
	var input struct {
		Comment string `json:"comment"`
		Version *int64 `json:"version"`
	}
	if err := decodeJSON(w, r, &input); err != nil {
		return err
	}
	if input.Version == nil {
		return projects.ErrInvalid
	}
	visibleEarliest, err := earliestVisibleVersion(r.Context(), tx, access, false)
	if err != nil {
		return err
	}
	if *input.Version < visibleEarliest {
		return projects.ErrForbidden
	}
	item, err := insertLabel(r.Context(), tx, access, *input.Version, input.Comment)
	if err != nil {
		return err
	}
	sendJSON(w, item)
	return nil
}

func (s *Service) deleteLabel(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	if !canReview(access.role) {
		return projects.ErrForbidden
	}
	err := removeLabel(r.Context(), tx, access, r.PathValue("labelID"))
	if errors.Is(err, errLabelOwner) {
		return projects.ErrNotFound
	}
	if err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}
