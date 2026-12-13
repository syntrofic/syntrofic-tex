package templates

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/templates", s.listHTTP)
	mux.HandleFunc("GET /api/template", s.detailHTTP)
	mux.HandleFunc("GET /template/{templateID}/preview", s.artifactHTTP)
	mux.HandleFunc("GET /template/{templateID}/zip", s.zipHTTP)
	publish, edit := s.manage(s.publishHTTP), s.manage(s.editHTTP)
	mux.HandleFunc("POST /template/{target}/{action}", func(w http.ResponseWriter, r *http.Request) {
		target, action := r.PathValue("target"), r.PathValue("action")
		if target == "new" {
			r.SetPathValue("projectID", action)
			publish(w, r)
		} else if action == "edit" {
			r.SetPathValue("templateID", target)
			edit(w, r)
		} else {
			http.NotFound(w, r)
		}
	})
	mux.HandleFunc("DELETE /template/{templateID}/delete", s.manage(s.deleteHTTP))
	mux.HandleFunc("POST /project/new/template/post_back", s.copyHTTP)
}

func (s *Service) manage(handle func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, loggedIn := auth.UserID(r.Context())
		if !loggedIn {
			respond(w, http.StatusUnauthorized, map[string]any{"message": "Authentication required."})
			return
		}
		if !s.CanManage(userID) {
			respondError(w, projects.ErrForbidden)
			return
		}
		handle(w, r, userID)
	}
}

func (s *Service) listHTTP(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	params := listQuery{Category: query.Get("category"), Sort: query.Get("by"), Order: query.Get("order"), Search: query.Get("q"),
		Page: queryInt(query.Get("page"), 1), Size: min(queryInt(query.Get("pageSize"), 9), 50)}
	if params.Category == "" {
		params.Category = "all"
	}
	if params.Sort == "" {
		params.Sort = "lastUpdated"
	}
	if params.Order == "" {
		params.Order = "desc"
	}
	if params.Sort != "lastUpdated" && params.Sort != "name" || params.Order != "asc" && params.Order != "desc" || len(params.Search) > 4096 {
		respond(w, http.StatusBadRequest, map[string]any{"message": "Invalid sorting criteria"})
		return
	}
	count, templates, err := s.list(r.Context(), params)
	if err != nil {
		respondError(w, err)
		return
	}
	respond(w, http.StatusOK, map[string]any{"totalSize": count, "templates": templates})
}

func queryInt(value string, fallback int) int {
	number, err := strconv.ParseInt(value, 10, 31)
	if err != nil || number == 0 {
		return fallback
	}
	return max(int(number), 1)
}

func (s *Service) detailHTTP(w http.ResponseWriter, r *http.Request) {
	userID, _ := auth.UserID(r.Context())
	query := r.URL.Query()
	t, err := s.Detail(r.Context(), userID, query.Get("key"), query.Get("val"))
	switch {
	case errors.Is(err, projects.ErrNotFound):
		respond(w, http.StatusOK, nil)
	case err != nil:
		respondError(w, err)
	default:
		respond(w, http.StatusOK, t)
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, data any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(data); err != nil {
		return projects.ErrInvalid
	}
	if decoder.Decode(new(json.RawMessage)) != io.EOF {
		return projects.ErrInvalid
	}
	return nil
}

func (s *Service) publishHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	var form publishForm
	if err := decodeBody(w, r, &form); err != nil {
		respondError(w, err)
		return
	}
	id, err := s.publish(r.Context(), userID, r.PathValue("projectID"), form)
	switch {
	case errors.Is(err, errConflict):
		respond(w, http.StatusConflict, map[string]any{
			"message": "A template with this title already exists. Do you want to overwrite it?", "canOverride": true,
		})
	case errors.Is(err, errNoBuild):
		respond(w, http.StatusBadRequest, map[string]any{"message": "Failed to publish as a template. Recompile from scratch"})
	case errors.Is(err, errNoMain):
		respond(w, http.StatusBadRequest, map[string]any{"message": "Failed to publish as a template. Please set the main file"})
	case err != nil:
		respondError(w, err)
	default:
		respond(w, http.StatusOK, map[string]string{"template_id": id})
	}
}

func (s *Service) editHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	var form Form
	if err := decodeBody(w, r, &form); err != nil {
		respondError(w, err)
		return
	}
	t, err := s.edit(r.Context(), userID, r.PathValue("templateID"), form)
	if err != nil {
		respondError(w, err)
		return
	}
	respond(w, http.StatusOK, t)
}

func (s *Service) deleteHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	var input struct {
		Version string `json:"version"`
	}
	if err := decodeBody(w, r, &input); err != nil {
		respondError(w, err)
		return
	}
	if err := s.delete(r.Context(), userID, r.PathValue("templateID"), input.Version); err != nil {
		respondError(w, err)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func validVersion(version string) bool {
	if version == "" || strings.IndexFunc(version, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return false
	}
	value, err := strconv.ParseInt(version, 10, 64)
	return err == nil && value > 0 && version == strconv.FormatInt(value, 10)
}

func templateTarget(r *http.Request) (string, string, bool) {
	id, version := r.PathValue("templateID"), r.URL.Query().Get("version")
	return id, version, kernel.ValidObjectID(id) && validVersion(version)
}

func (s *Service) artifactHTTP(w http.ResponseWriter, r *http.Request) {
	id, version, ok := templateTarget(r)
	style := r.URL.Query().Get("style")
	if !ok || (style != "" && style != "preview" && style != "thumbnail") {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	var data []byte
	var err error
	contentType := "application/pdf"
	filename := "template.pdf"
	var updated time.Time
	if style == "" {
		err = s.db.QueryRowContext(ctx, `SELECT pdf,updated_at FROM syntrofic_tex.templates WHERE id=$1 AND version::text=$2`,
			id, version).Scan(&data, &updated)
	} else {
		column := "preview_object_id"
		if style == "thumbnail" {
			column = "thumbnail_object_id"
		}
		var imageID string
		err = s.db.QueryRowContext(ctx, `SELECT `+column+`,updated_at FROM syntrofic_tex.templates WHERE id=$1 AND version::text=$2`,
			id, version).Scan(&imageID, &updated)
		if err == nil {
			data, err = s.projects.ReadTemplatePreview(ctx, imageID)
		}
		contentType, filename = "image/jpeg", style+".jpg"
	}
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		respondError(w, err)
		return
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, filename, updated, bytes.NewReader(data))
}

func (s *Service) zipHTTP(w http.ResponseWriter, r *http.Request) {
	id, version, ok := templateTarget(r)
	if !ok {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	var encoded []byte
	var updated time.Time
	err := s.db.QueryRowContext(ctx, `SELECT source_snapshot,updated_at FROM syntrofic_tex.templates
		WHERE id=$1 AND version::text=$2`, id, version).Scan(&encoded, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		respondError(w, err)
		return
	}
	snapshot, err := decodeSnapshot(encoded)
	if err != nil {
		respondError(w, err)
		return
	}
	archive, err := os.CreateTemp("", "syntrofic-template-*.zip")
	if err != nil {
		respondError(w, err)
		return
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	if err := s.projects.WriteSnapshotZIP(ctx, archive, snapshot); err != nil {
		respondError(w, err)
		return
	}
	filename := "template_" + id + "_v" + version + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-cache")
	http.ServeContent(w, r, filename, updated, archive)
}

func (s *Service) copyHTTP(w http.ResponseWriter, r *http.Request) {
	userID, ok := auth.UserID(r.Context())
	if !ok {
		http.Error(w, "Authentication required.", http.StatusUnauthorized)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 24<<10)
	if err := r.ParseForm(); err != nil {
		respondError(w, projects.ErrInvalid)
		return
	}
	id, version := r.PostForm.Get("templateId"), r.PostForm.Get("templateVersionId")
	if !kernel.ValidObjectID(id) || !validVersion(version) {
		http.NotFound(w, r)
		return
	}
	ctx := r.Context()
	projectID, err := s.projects.CreateFromTemplateLoader(ctx, userID, func(tx *sql.Tx) (string, string, projects.Snapshot, error) {
		var encoded []byte
		var name, language string
		err := tx.QueryRowContext(ctx, `SELECT source_snapshot,name,language FROM syntrofic_tex.templates
			WHERE id=$1 AND version::text=$2 FOR SHARE`, id, version).Scan(&encoded, &name, &language)
		if errors.Is(err, sql.ErrNoRows) {
			return "", "", projects.Snapshot{}, projects.ErrNotFound
		}
		if err != nil {
			return "", "", projects.Snapshot{}, err
		}
		snapshot, err := decodeSnapshot(encoded)
		return name, language, snapshot, err
	})
	if errors.Is(err, projects.ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		respondError(w, err)
		return
	}
	http.Redirect(w, r, "/project/"+projectID, http.StatusSeeOther)
}

func respondError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, projects.ErrForbidden):
		respond(w, http.StatusForbidden, map[string]string{"message": "Forbidden."})
	case errors.Is(err, projects.ErrNotFound):
		respond(w, http.StatusNotFound, map[string]string{"message": "Template not found."})
	case errors.Is(err, projects.ErrInvalid):
		message := strings.TrimPrefix(err.Error(), projects.ErrInvalid.Error()+": ")
		if message == projects.ErrInvalid.Error() {
			message = "Invalid template data."
		}
		respond(w, http.StatusBadRequest, map[string]string{"message": message})
	case errors.Is(err, errConflict):
		respond(w, http.StatusConflict, map[string]string{"message": "A template with this title already exists."})
	default:
		slog.Error("template gallery request failed", "error", err)
		respond(w, http.StatusServiceUnavailable, map[string]string{"message": "The template gallery is unavailable."})
	}
}

func respond(w http.ResponseWriter, code int, data any) {
	w.Header().Set("Cache-Control", "no-store")
	_ = httpapp.WriteJSON(w, code, data)
}
