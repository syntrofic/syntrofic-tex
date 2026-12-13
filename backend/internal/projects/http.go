package projects

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

const maxJSONBody = 64 << 10

type endpoint func(http.ResponseWriter, *http.Request, string) error

type projectRouteAccess int

const (
	accountsOnly projectRouteAccess = iota
	guestReadAccess
	guestWriteAccess
)

func (s *Service) Register(mux *http.ServeMux, userID func(*http.Request) (string, bool)) {
	register := func(pattern string, access projectRouteAccess, handler endpoint) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			id, ok := userID(r)
			w.Header().Set("Cache-Control", "private, no-store")
			if !ok && access != accountsOnly {
				guest, found := iam.ProjectGuestFor(r.Context(), r.PathValue("projectID"))
				if found && access == guestWriteAccess && guest.Role != "readAndWrite" {
					writeError(w, r, ErrForbidden)
					return
				}
				id, ok = guest.UserID, found
			}
			if !ok || invalidOwner(id) != nil {
				http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
				return
			}
			if err := handler(w, r, id); err != nil {
				writeError(w, r, err)
			}
		})
	}
	handle := func(pattern string, handler endpoint) { register(pattern, accountsOnly, handler) }
	handle("POST /api/project", s.listProjects)
	handle("GET /user/projects", s.listActiveProjects)
	handle("GET /project/download/zip", s.downloadProjectsZIP)
	handle("POST /project/new", s.createProject)
	handle("POST /project/new/upload", s.uploadZIP)
	handle("GET /tag", s.listTagsHTTP)
	handle("POST /tag", s.createTagHTTP)
	handle("POST /tag/{tagID}/rename", s.editTagHTTP(true))
	handle("POST /tag/{tagID}/edit", s.editTagHTTP(false))
	handle("DELETE /tag/{tagID}", s.deleteTagHTTP)
	handle("POST /tag/{tagID}/project/{projectID}", s.updateTagProjectsHTTP(true, false))
	handle("POST /tag/{tagID}/projects", s.updateTagProjectsHTTP(true, true))
	handle("DELETE /tag/{tagID}/project/{projectID}", s.updateTagProjectsHTTP(false, false))
	handle("POST /tag/{tagID}/projects/remove", s.updateTagProjectsHTTP(false, true))
	handle("POST /project/{projectID}/rename", s.renameProjectHTTP)
	for _, prefix := range []string{"/project", "/Project"} {
		mux.HandleFunc("POST "+prefix+"/{projectID}/clone", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			id, ok := userID(r)
			if !ok || invalidOwner(id) != nil {
				if _, guest := iam.ProjectGuestFor(r.Context(), r.PathValue("projectID")); guest {
					_ = writeJSON(w, map[string]string{"redir": "/login"})
					return
				}
				http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
				return
			}
			if err := s.cloneProjectHTTP(w, r, id); err != nil {
				writeError(w, r, err)
			}
		})
		handle("DELETE "+prefix+"/{projectID}", s.deleteProjectHTTP)
	}
	register("POST /project/{projectID}/settings", guestWriteAccess, s.settingsHTTP)
	for _, prefix := range []string{"/project", "/Project"} {
		for _, state := range []string{"archive", "trash"} {
			for _, method := range []string{http.MethodPost, http.MethodDelete} {
				handle(method+" "+prefix+"/{projectID}/"+state, func(w http.ResponseWriter, r *http.Request, userID string) error {
					if err := s.setMemberState(r.Context(), userID, r.PathValue("projectID"), state, method == http.MethodPost); err != nil {
						return err
					}
					w.WriteHeader(http.StatusOK)
					return nil
				})
			}
		}
	}
	handle("GET /project/{projectID}/entities", s.getEntities)
	metadataAccess := accountsOnly
	if s.sharing.guest.edit {
		metadataAccess = guestReadAccess
	}
	register("GET /project/{projectID}/metadata", metadataAccess, s.getMetadata)
	register("POST /project/{projectID}/doc/{entityID}/metadata", metadataAccess, s.refreshDocumentMetadata)
	s.registerSharing(handle)
	s.registerGuestLinkRoutes(mux, userID)
	register("GET /project/{projectID}/tokens", guestReadAccess, s.legacyTokensHTTP)
	register("POST /project/{projectID}/doc", guestWriteAccess, s.createEntity("doc"))
	register("POST /project/{projectID}/folder", guestWriteAccess, s.createEntity("folder"))
	register("POST /project/{projectID}/{kind}/{entityID}/rename", guestWriteAccess, s.renameEntityHTTP)
	register("POST /project/{projectID}/{kind}/{entityID}/move", guestWriteAccess, s.moveEntityHTTP)
	for _, kind := range []string{"doc", "file", "folder"} {
		register("DELETE /project/{projectID}/"+kind+"/{entityID}", guestWriteAccess, s.deleteEntityHTTP(kind))
	}
	for _, prefix := range []string{"/project", "/Project"} {
		register("POST "+prefix+"/{projectID}/upload", guestWriteAccess, s.uploadEditorFile)
		register("GET "+prefix+"/{projectID}/doc/{entityID}/download", guestReadAccess, s.downloadDocument)
		register("GET "+prefix+"/{projectID}/file/{entityID}", guestReadAccess, s.downloadFile)
		register("GET "+prefix+"/{projectID}/download/zip", guestReadAccess, s.downloadZIP)
	}
	s.registerNotificationRoutes(mux, userID)
}

func readJSON(w http.ResponseWriter, r *http.Request, out any) error {
	return decodeJSONBody(w, r, out, false)
}

func readOptionalJSON(w http.ResponseWriter, r *http.Request, out any) error {
	return decodeJSONBody(w, r, out, true)
}

func decodeJSONBody(w http.ResponseWriter, r *http.Request, out any, allowEmpty bool) error {
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxJSONBody))
	d.DisallowUnknownFields()
	if err := d.Decode(out); err != nil {
		if allowEmpty && errors.Is(err, io.EOF) {
			return nil
		}
		return ErrInvalid
	}
	if err := d.Decode(new(any)); !errors.Is(err, io.EOF) {
		return ErrInvalid
	}
	return nil
}

func writeJSON(w http.ResponseWriter, value any) error {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	return json.NewEncoder(w).Encode(value)
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	status := http.StatusInternalServerError
	message := http.StatusText(status)
	switch {
	case errors.Is(err, ErrInvalid):
		status, message = http.StatusBadRequest, http.StatusText(http.StatusBadRequest)
	case errors.Is(err, ErrLimit):
		status, message = http.StatusBadRequest, ErrLimit.Error()
	case errors.Is(err, ErrConflict):
		status, message = http.StatusBadRequest, ErrConflict.Error()
	case errors.Is(err, errRootFolder):
		status, message = http.StatusUnprocessableEntity, errRootFolder.Error()
	case errors.Is(err, ErrNotFound):
		status, message = http.StatusNotFound, http.StatusText(http.StatusNotFound)
	case errors.Is(err, ErrImageStoreUnavailable):
		status, message = http.StatusServiceUnavailable, ErrImageStoreUnavailable.Error()
	case errors.Is(err, errInvitationDelivery):
		status, message = http.StatusServiceUnavailable, errInvitationDelivery.Error()
	case errors.Is(err, errSharingRateLimited):
		status, message = http.StatusTooManyRequests, errSharingRateLimited.Error()
	case errors.Is(err, ErrForbidden):
		status, message = http.StatusForbidden, http.StatusText(http.StatusForbidden)
	default:
		slog.Error("project request failed", "pattern", r.Pattern)
	}
	http.Error(w, message, status)
}

func (s *Service) listProjects(w http.ResponseWriter, r *http.Request, userID string) error {
	var input dashboardQuery
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	list, err := s.dashboard(r.Context(), userID, input)
	if err != nil {
		return err
	}
	return writeJSON(w, struct {
		TotalSize int                `json:"totalSize"`
		Projects  []DashboardProject `json:"projects"`
	}{len(list), list})
}

func (s *Service) listActiveProjects(w http.ResponseWriter, r *http.Request, userID string) error {
	list, err := s.dashboard(r.Context(), userID, dashboardQuery{})
	if err != nil {
		return err
	}
	type project struct {
		ID          string `json:"_id"`
		Name        string `json:"name"`
		AccessLevel string `json:"accessLevel"`
	}
	result := []project{}
	for _, p := range list {
		if !p.Archived && !p.Trashed {
			result = append(result, project{p.ID, p.Name, p.AccessLevel})
		}
	}
	return writeJSON(w, struct {
		Projects []project `json:"projects"`
	}{result})
}

func (s *Service) createProject(w http.ResponseWriter, r *http.Request, userID string) error {
	var input struct {
		Name     string `json:"projectName"`
		Template string `json:"template"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	p, err := s.Create(r.Context(), userID, input.Name, input.Template)
	if err != nil {
		return err
	}
	return writeJSON(w, p)
}

func (s *Service) renameProjectHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input struct {
		Name string `json:"newProjectName"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	if err := s.renameProject(r.Context(), userID, r.PathValue("projectID"), input.Name); err != nil {
		return err
	}
	w.WriteHeader(http.StatusOK)
	return nil
}

func (s *Service) settingsHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var input settingsRequest
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	if err := s.updateSettings(r.Context(), userID, r.PathValue("projectID"), input); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) getEntities(w http.ResponseWriter, r *http.Request, userID string) error {
	projectID := r.PathValue("projectID")
	entities, err := s.entities(r.Context(), userID, projectID)
	if err != nil {
		return err
	}
	return writeJSON(w, struct {
		ProjectID string       `json:"project_id"`
		Entities  []EntityPath `json:"entities"`
	}{projectID, entities})
}

func (s *Service) getMetadata(w http.ResponseWriter, r *http.Request, userID string) error {
	projectID := r.PathValue("projectID")
	metadata, err := s.metadata(r.Context(), userID, projectID)
	if err != nil {
		return err
	}
	return writeJSON(w, struct {
		ProjectID   string                      `json:"projectId"`
		ProjectMeta map[string]documentMetadata `json:"projectMeta"`
	}{projectID, metadata})
}

func (s *Service) createEntity(kind string) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		var input struct {
			Name     string `json:"name"`
			ParentID string `json:"parent_folder_id"`
		}
		if err := readJSON(w, r, &input); err != nil {
			return err
		}
		item, err := s.addEntry(r.Context(), userID, r.PathValue("projectID"), input.ParentID, kind, input.Name)
		if err != nil {
			return err
		}
		if kind == "folder" {
			return writeJSON(w, Folder{ID: item.id, Name: item.name, Folders: []Folder{}, Docs: []Document{}, Files: []File{}})
		}
		return writeJSON(w, Document{ID: item.id, Name: item.name})
	}
}

func validKind(kind string) bool {
	return kind == "doc" || kind == "file" || kind == "folder"
}

func (s *Service) renameEntityHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	kind := r.PathValue("kind")
	if !validKind(kind) {
		return ErrNotFound
	}
	var input struct {
		Name   string `json:"name"`
		Source string `json:"source"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	if err := s.renameEntry(r.Context(), userID, r.PathValue("projectID"), kind, r.PathValue("entityID"), input.Name); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) moveEntityHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	kind := r.PathValue("kind")
	if !validKind(kind) {
		return ErrNotFound
	}
	var input struct {
		FolderID string `json:"folder_id"`
		Source   string `json:"source"`
	}
	if err := readJSON(w, r, &input); err != nil {
		return err
	}
	if err := s.moveEntry(r.Context(), userID, r.PathValue("projectID"), kind, r.PathValue("entityID"), input.FolderID); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) deleteEntityHTTP(kind string) endpoint {
	return func(w http.ResponseWriter, r *http.Request, userID string) error {
		if err := s.deleteEntry(r.Context(), userID, r.PathValue("projectID"), kind, r.PathValue("entityID")); err != nil {
			return err
		}
		w.WriteHeader(http.StatusNoContent)
		return nil
	}
}

func (s *Service) downloadDocument(w http.ResponseWriter, r *http.Request, userID string) error {
	doc, err := s.ReadDocument(r.Context(), userID, r.PathValue("projectID"), r.PathValue("entityID"))
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": doc.Name}))
	_, err = io.WriteString(w, doc.Content)
	return err
}

func (s *Service) downloadFile(w http.ResponseWriter, r *http.Request, userID string) error {
	projectID, entryID := r.PathValue("projectID"), r.PathValue("entityID")
	if !kernel.ValidObjectID(projectID) || !kernel.ValidObjectID(entryID) {
		return ErrNotFound
	}
	var file entry
	err := s.db.QueryRowContext(r.Context(), `
		SELECT e.name, e.asset, e.created_at, coalesce(a.git_hash, ''),
		       coalesce(a.content_type, ''), coalesce(a.image_object_id, ''),
		       CASE WHEN a.image_object_id IS NULL THEN a.content ELSE NULL::bytea END
		  FROM syntrofic_tex.project_entries e
		  LEFT JOIN syntrofic_tex.project_attachments a ON a.project_id = e.project_id AND a.entry_id = e.id
		  JOIN syntrofic_tex.project_members m ON m.project_id = e.project_id AND m.user_id = $2
		       AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
		 WHERE e.project_id = $1 AND e.id = $3 AND e.kind = 'file'`, projectID, userID, entryID).
		Scan(&file.name, &file.asset, &file.created, &file.hash, &file.contentType, &file.imageObjectID, &file.data)
	if err != nil {
		return notFound(err)
	}
	contentType, disposition := file.contentType, "attachment"
	if file.asset != uploadedAsset {
		contentType, disposition = "image/jpeg", "inline"
	} else if contentType == "application/pdf" || strings.HasPrefix(contentType, "image/") && contentType != "image/svg+xml" {
		disposition = "inline"
	}
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Disposition", mime.FormatMediaType(disposition, map[string]string{"filename": file.name}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if file.asset == uploadedAsset && file.imageObjectID != "" && s.images != nil {
		if rc, _, ok, err := s.images.OpenReadSeeker(r.Context(), file.imageObjectID); err == nil && ok {
			defer rc.Close()
			http.ServeContent(w, r, file.name, file.created, rc)
			return nil
		}
	}
	data, err := s.attachmentBytes(r.Context(), file)
	if err != nil {
		return err
	}
	http.ServeContent(w, r, file.name, file.created, bytes.NewReader(data))
	return nil
}

func (s *Service) downloadZIP(w http.ResponseWriter, r *http.Request, userID string) error {
	snapshot, err := s.Snapshot(r.Context(), userID, r.PathValue("projectID"))
	if err != nil {
		return err
	}
	var archive bytes.Buffer
	if err := s.writeProjectZIP(r.Context(), &archive, snapshot); err != nil {
		return err
	}
	name := strings.TrimSpace(snapshot.Name) + ".zip"
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": name}))
	_, err = w.Write(archive.Bytes())
	return err
}
