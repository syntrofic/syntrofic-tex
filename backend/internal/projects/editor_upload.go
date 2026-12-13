package projects

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"path"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

var (
	errUploadName   = errors.New("invalid_filename")
	errUploadFolder = errors.New("folder_not_found")
	encodedSlash    = regexp.MustCompile(`(?i)%2f|%5c`)
	encodedDotPath  = regexp.MustCompile(`(?i)^(?:\.|%2e){2}(?:[?#]| *$)`)
)

type editorUploadResult struct {
	Success    bool   `json:"success"`
	EntityID   string `json:"entity_id,omitempty"`
	EntityType string `json:"entity_type,omitempty"`
	Hash       string `json:"hash,omitempty"`
	Error      string `json:"error,omitempty"`
}

// UploadedDocument describes a committed replacement of the text in an
// existing document. Transport adapters apply the same edit to open replicas.
type UploadedDocument struct {
	ID, AuthorID  string
	Before, After string
	Source        string
	Version       int64
	Update        []byte
}

type uploadDestination struct {
	parentID string
	name     string
	folders  []string
}

type uploadFolder struct {
	parent string
	folder Folder
}

func validUploadName(name string) bool {
	if !utf8.ValidString(name) || strings.TrimSpace(name) != name || !validEntryName(name) || strings.ContainsRune(name, '*') {
		return false
	}
	for _, r := range name {
		if r > 0xffff {
			return false
		}
	}
	switch name {
	case "prototype", "constructor", "toString", "toLocaleString", "valueOf", "hasOwnProperty", "isPrototypeOf",
		"propertyIsEnumerable", "__defineGetter__", "__lookupGetter__", "__defineSetter__", "__lookupSetter__", "__proto__":
		return false
	}
	for _, segment := range encodedSlash.Split(name, -1) {
		if encodedDotPath.MatchString(segment) {
			return false
		}
	}
	return true
}

func editorUploadDestination(r *http.Request) (uploadDestination, error) {
	var target uploadDestination
	get := func(key string) string {
		values := r.MultipartForm.Value[key]
		if len(values) == 1 {
			return values[0]
		}
		return ""
	}
	if len(r.MultipartForm.Value["name"]) != 1 || !validUploadName(get("name")) {
		return target, errUploadName
	}
	target.name = get("name")
	query := r.URL.Query()
	if len(query["folder_id"]) > 1 || len(r.MultipartForm.Value["targetFolderId"]) > 1 {
		return target, errUploadFolder
	}
	target.parentID = query.Get("folder_id")
	if target.parentID == "" {
		target.parentID = get("targetFolderId")
	}
	if target.parentID != "" && !kernel.ValidObjectID(target.parentID) {
		return target, errUploadFolder
	}
	if len(r.MultipartForm.Value["relativePath"]) > 1 {
		return target, errUploadName
	}
	relative := get("relativePath")
	if relative == "" || relative == "null" {
		return target, nil
	}
	relative = strings.TrimPrefix(relative, "/")
	if len(relative) > 4096 || strings.ContainsRune(relative, '\\') || drivePath.MatchString(relative) {
		return target, errUploadName
	}
	parts := strings.Split(relative, "/")
	if len(parts) > maxImportDepth || utf16Length(relative) > 1024 || !validUploadName(strings.TrimSpace(parts[len(parts)-1])) {
		return target, errUploadName
	}
	target.folders = parts[:len(parts)-1]
	for _, part := range target.folders {
		if !validUploadName(part) {
			return target, errUploadName
		}
	}
	return target, nil
}

func (s *Service) uploadEditorFile(w http.ResponseWriter, r *http.Request, userID string) error {
	projectID := r.PathValue("projectID")
	if err := s.checkUploadAccess(r.Context(), userID, projectID); err != nil {
		return writeEditorUploadError(w, err)
	}
	part, err := receiveUploadPart(w, r)
	if r.MultipartForm != nil {
		defer r.MultipartForm.RemoveAll()
	}
	if err != nil {
		return writeEditorUploadError(w, err)
	}
	target, err := editorUploadDestination(r)
	if err != nil {
		return writeEditorUploadError(w, err)
	}
	file, err := part.Open()
	if err != nil {
		return writeEditorUploadError(w, err)
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, maxAttachmentBytes+1))
	if err != nil {
		return writeEditorUploadError(w, err)
	}
	if len(data) > maxAttachmentBytes {
		return writeEditorUploadError(w, ErrUploadTooLarge)
	}
	result, err := s.saveEditorUpload(r.Context(), userID, projectID, target, data)
	if err != nil {
		return writeEditorUploadError(w, err)
	}
	return writeJSON(w, result)
}

func (s *Service) checkUploadAccess(ctx context.Context, userID, projectID string) error {
	if !kernel.ValidObjectID(projectID) {
		return ErrNotFound
	}
	var role string
	err := s.db.QueryRowContext(ctx, `SELECT coalesce(m.role,'') FROM syntrofic_tex.projects p
		LEFT JOIN syntrofic_tex.project_members m ON m.project_id=p.id AND m.user_id=$2
		AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
		WHERE p.id=$1 AND p.deleted_at IS NULL`, projectID, userID).Scan(&role)
	if err != nil {
		return notFound(err)
	}
	if !editorRole(role) {
		return ErrForbidden
	}
	return nil
}

func writeEditorUploadError(w http.ResponseWriter, err error) error {
	status, message := http.StatusUnprocessableEntity, ""
	switch {
	case errors.Is(err, errUploadName), errors.Is(err, errUploadFolder):
		message = err.Error()
	case errors.Is(err, ErrLimit):
		message = "project_has_too_many_files"
	case errors.Is(err, ErrConflict):
		message = "duplicate_file_name"
	case errors.Is(err, ErrUploadTooLarge):
		status, message = http.StatusRequestEntityTooLarge, "file_too_large"
	case errors.Is(err, errImageRejected):
		message = "upload_failed"
	case errors.Is(err, ErrForbidden):
		status = http.StatusForbidden
	case errors.Is(err, ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, ErrInvalid):
		status = http.StatusBadRequest
	case errors.Is(err, ErrImageStoreUnavailable):
		status = http.StatusServiceUnavailable
	default:
		slog.Warn("editor file upload failed")
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	return writeJSON(w, editorUploadResult{Error: message})
}

func editorUploadType(name string, data []byte) (kind, contentType, contents string) {
	kind, contentType = classifyImport(name, data)
	if kind == "image" {
		return kind, contentType, ""
	}
	if content, editable := EditableUploadText(name, data); editable {
		return "doc", "", content
	}
	if kind == "doc" {
		contentType = "application/octet-stream"
	}
	return "file", contentType, ""
}

// EditableUploadText applies the original file picker's text classification,
// subject to the editor's BMP, NUL and length limits.
func EditableUploadText(name string, data []byte) (string, bool) {
	if len(data) > 3*maxEditableChars || !rootExtension(name) &&
		!slices.Contains(editableExtensions, strings.ToLower(path.Ext(name))) &&
		!slices.Contains(editableNames, strings.ToLower(name)) {
		return "", false
	}
	var decoded string
	switch {
	case utf8.Valid(data):
		decoded = string(data)
	case bytes.HasPrefix(data, []byte{0xff, 0xfe}):
		var text strings.Builder
		for offset := 0; offset+1 < len(data); offset += 2 {
			unit := binary.LittleEndian.Uint16(data[offset:])
			if unit >= 0xd800 && unit <= 0xdfff {
				return "", false
			}
			text.WriteRune(rune(unit))
		}
		decoded = text.String()
	default:
		var text strings.Builder
		for _, value := range data {
			text.WriteRune(rune(value))
		}
		decoded = text.String()
	}
	characters := 0
	for _, char := range decoded {
		characters++
		if char > 0xffff || char == 0 || characters >= maxEditableChars {
			return "", false
		}
	}
	return strings.ReplaceAll(strings.ReplaceAll(decoded, "\r\n", "\n"), "\r", "\n"), true
}

func (s *Service) saveEditorUpload(ctx context.Context, userID, projectID string, target uploadDestination, data []byte) (editorUploadResult, error) {
	unlock := s.lockTree(projectID)
	defer unlock()
	kind, contentType, text := editorUploadType(target.name, data)
	var uploaded, previous entry
	var folders []uploadFolder
	var stagedImage string
	var changedDocument UploadedDocument
	commitAttempted := false
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		parent, err := folderID(ctx, tx, projectID, target.parentID)
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalid) {
			return errUploadFolder
		}
		if err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.project_entries WHERE project_id=$1`, projectID).Scan(&count); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `SELECT set_config('syntrofic_tex.history_origin', '{"kind":"upload"}', true)`); err != nil {
			return err
		}
		parent, folders, err = ensureUploadFolders(ctx, tx, projectID, parent, target.folders, count)
		if err != nil {
			return err
		}
		previous, err = lookupUploadChild(ctx, tx, projectID, parent, target.name)
		if err != nil {
			return err
		}
		if previous.kind == "folder" {
			return ErrConflict
		}
		if previous.kind == "doc" && kind == "doc" {
			uploaded = previous
			if s.tree.replaceDoc == nil {
				return errors.New("editor upload document writer is unavailable")
			}
			changedDocument, err = s.tree.replaceDoc(ctx, tx, projectID, previous.id, userID, text)
			return err
		}
		if previous.id != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, previous.id); err != nil {
				return err
			}
		} else if count+len(folders) >= maxProjectEntries+1 {
			return ErrLimit
		}
		uploaded = entry{id: id(), parentID: parent, kind: kind, name: target.name}
		if kind == "doc" {
			err = insertEntry(ctx, tx, projectID, uploaded.id, parent, "doc", target.name, text, nil)
		} else {
			uploaded.kind = "file"
			uploaded.hash = GitBlobHash(data)
			stagedImage, err = s.insertImportedAttachment(ctx, tx, projectID, uploaded.id, parent, target.name, kind, contentType, data)
		}
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT created_at FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, uploaded.id).Scan(&uploaded.created); err != nil {
			return err
		}
		if err := touchProject(ctx, tx, projectID, userID); err != nil {
			return err
		}
		commitAttempted = true
		return nil
	})
	if err != nil {
		if stagedImage != "" && !commitAttempted {
			s.discardStagedImages([]string{stagedImage})
		}
		return editorUploadResult{}, err
	}
	s.publishUpload(ctx, projectID, userID, folders, previous, uploaded, changedDocument)
	return editorUploadResult{Success: true, EntityID: uploaded.id, EntityType: uploaded.kind, Hash: uploaded.hash}, nil
}

func lookupUploadChild(ctx context.Context, tx *sql.Tx, projectID, parentID, name string) (entry, error) {
	child := entry{parentID: parentID, name: name}
	err := tx.QueryRowContext(ctx, `SELECT id,kind FROM syntrofic_tex.project_entries WHERE project_id=$1 AND parent_id=$2 AND name=$3`,
		projectID, parentID, name).Scan(&child.id, &child.kind)
	if errors.Is(err, sql.ErrNoRows) {
		return child, nil
	}
	return child, err
}

func ensureUploadFolders(ctx context.Context, tx *sql.Tx, projectID, parent string, names []string, count int) (string, []uploadFolder, error) {
	var created []uploadFolder
	for _, name := range names {
		child, err := lookupUploadChild(ctx, tx, projectID, parent, name)
		if err != nil {
			return "", nil, err
		}
		if child.kind == "folder" {
			parent = child.id
			continue
		}
		if child.kind != "" {
			return "", nil, ErrConflict
		}
		if count+len(created) >= maxProjectEntries+1 {
			return "", nil, ErrLimit
		}
		folder := Folder{ID: id(), Name: name, Folders: []Folder{}, Docs: []Document{}, Files: []File{}}
		if err := insertEntry(ctx, tx, projectID, folder.ID, parent, "folder", name, nil, nil); err != nil {
			return "", nil, err
		}
		created = append(created, uploadFolder{parent, folder})
		parent = folder.ID
	}
	return parent, created, nil
}

func (s *Service) publishUpload(ctx context.Context, projectID, author string, folders []uploadFolder, previous, uploaded entry, updated UploadedDocument) {
	for _, folder := range folders {
		s.publishTree(ctx, projectID, "reciveNewFolder", folder.parent, folder.folder, author)
	}
	if previous.id != "" && previous.id == uploaded.id {
		if len(updated.Update) != 0 {
			s.publishTree(ctx, projectID, "documentReplaced", updated)
		}
		return
	}
	if previous.id != "" {
		source := "upload"
		if previous.kind == "doc" {
			source = "convertDocToFile"
		} else if uploaded.kind == "doc" {
			source = "convertFileToDoc"
		}
		s.publishTree(ctx, projectID, "removeEntity", previous.id, source)
	}
	if uploaded.kind == "doc" {
		s.publishTree(ctx, projectID, "reciveNewDoc", uploaded.parentID, Document{ID: uploaded.id, Name: uploaded.name}, "upload", author)
	} else {
		s.publishTree(ctx, projectID, "reciveNewFile", uploaded.parentID,
			File{ID: uploaded.id, Name: uploaded.name, Created: upstreamTimestamp(uploaded.created), Hash: uploaded.hash}, "upload", nil, author)
	}
}

var (
	ErrUnlinkedFile      = errors.New("not a linked file")
	ErrReferenceImporter = errors.New("you are not the user who originally imported this file")
)

// LinkedReference is the source metadata exposed by the original file tree.
// Account credentials are stored separately and never travel with the project.
type LinkedReference struct {
	Provider      string    `json:"provider"`
	GroupID       string    `json:"group_id,omitempty"`
	Format        string    `json:"format,omitempty"`
	URL           string    `json:"url,omitempty"`
	SourceProject string    `json:"source_project_id,omitempty"`
	SourceEntity  string    `json:"source_entity_path,omitempty"`
	SourceOutput  string    `json:"source_output_file_path,omitempty"`
	BuildID       string    `json:"build_id,omitempty"`
	ImporterID    string    `json:"importer_id,omitempty"`
	ImportedAt    time.Time `json:"importedAt"`
}

func (ref LinkedReference) MarshalJSON() ([]byte, error) {
	// Some legacy records predate import timestamps. Null lets the original
	// file view fall back to its creation date and keeps the storage key.
	type fields LinkedReference
	var at *time.Time
	if !ref.ImportedAt.IsZero() {
		at = &ref.ImportedAt
	}
	return json.Marshal(struct {
		fields
		ImportedAt *time.Time `json:"importedAt"`
	}{fields(ref), at})
}

func (ref LinkedReference) AccountLinked() bool {
	return ref.Provider == "mendeley" || ref.Provider == "zotero"
}

func (s *Service) CheckLinkedFileAccess(ctx context.Context, userID, projectID string) error {
	return s.checkUploadAccess(ctx, userID, projectID)
}

func (s *Service) LinkedReference(ctx context.Context, userID, projectID, fileID string) (LinkedReference, error) {
	if err := s.CheckLinkedFileAccess(ctx, userID, projectID); err != nil {
		return LinkedReference{}, err
	}
	ref, err := readLinkedReference(ctx, s.db, projectID, fileID)
	if err != nil {
		return LinkedReference{}, err
	}
	if ref.linked.AccountLinked() && ref.linked.ImporterID != userID {
		return LinkedReference{}, ErrReferenceImporter
	}
	return *ref.linked, nil
}

func readLinkedReference(ctx context.Context, query interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, projectID, fileID string) (entry, error) {
	if !kernel.ValidObjectID(fileID) {
		return entry{}, ErrNotFound
	}
	var linked []byte
	ref := entry{id: fileID, kind: "file"}
	err := query.QueryRowContext(ctx, `
		SELECT parent_id, name, linked_reference FROM syntrofic_tex.project_entries
		WHERE project_id = $1 AND id = $2 AND kind = 'file'`, projectID, fileID).
		Scan(&ref.parentID, &ref.name, &linked)
	if err != nil {
		return entry{}, notFound(err)
	}
	if len(linked) == 0 {
		return entry{}, ErrUnlinkedFile
	}
	if err := json.Unmarshal(linked, &ref.linked); err != nil {
		return entry{}, err
	}
	return ref, nil
}

// SaveLinkedReference stores the file and its source in the same project revision.
func (s *Service) SaveLinkedReference(ctx context.Context, userID, projectID, parentID, name, refreshing string, source LinkedReference, contents []byte) (File, error) {
	if len(contents) > maxAttachmentBytes {
		return File{}, ErrUploadTooLarge
	}
	switch source.Provider {
	case "zotero", "mendeley", "url", "project_file", "project_output_file":
	default:
		return File{}, ErrInvalid
	}
	if source.AccountLinked() {
		if !utf8.Valid(contents) || refreshing == "" && !strings.EqualFold(path.Ext(name), ".bib") {
			return File{}, ErrInvalid
		}
	}
	if refreshing == "" && !validUploadName(name) {
		return File{}, ErrInvalid
	}
	if contents == nil {
		contents = []byte{}
	}
	unlock := s.lockTree(projectID)
	defer unlock()

	var previous entry
	var stagedImage string
	var commitAttempted bool
	linked := File{ID: id(), Hash: GitBlobHash(contents)}
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		if refreshing != "" {
			current, err := readLinkedReference(ctx, tx, projectID, refreshing)
			if err != nil {
				return err
			}
			if current.linked.AccountLinked() && current.linked.ImporterID != userID {
				return ErrReferenceImporter
			}
			if current.linked.Provider != source.Provider {
				return ErrConflict
			}
			build := source.BuildID
			previous, parentID, name = current, current.parentID, current.name
			source = *current.linked
			if build != "" && source.Provider == "project_output_file" {
				source.BuildID = build
			}
		} else {
			parent, err := folderID(ctx, tx, projectID, parentID)
			if err != nil {
				return err
			}
			parentID = parent
			previous, err = lookupUploadChild(ctx, tx, projectID, parent, name)
			if err != nil {
				return err
			}
			if previous.id != "" {
				return ErrConflict
			}
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.project_entries
				WHERE project_id = $1`, projectID).Scan(&count); err != nil {
				return err
			}
			if count > maxProjectEntries {
				return ErrLimit
			}
		}
		source.ImportedAt = time.Now().UTC()
		if source.AccountLinked() {
			source.ImporterID = userID
		}
		encoded, err := json.Marshal(source)
		if err != nil {
			return err
		}
		if previous.id != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, previous.id); err != nil {
				return err
			}
		}
		kind, contentType := linkedAttachmentType(name, contents, source.AccountLinked())
		stagedImage, err = s.insertImportedAttachment(ctx, tx, projectID, linked.ID, parentID, name, kind, contentType, contents)
		if err != nil {
			return err
		}
		var created time.Time
		err = tx.QueryRowContext(ctx, `UPDATE syntrofic_tex.project_entries SET linked_reference=$3
			WHERE project_id=$1 AND id=$2 RETURNING created_at`, projectID, linked.ID, encoded).Scan(&created)
		if err != nil {
			return err
		}
		linked.Name, linked.Created, linked.LinkedFileData = name, upstreamTimestamp(created), &source
		if err := touchProject(ctx, tx, projectID, userID); err != nil {
			return err
		}
		commitAttempted = true
		return nil
	})
	if err != nil {
		if stagedImage != "" && !commitAttempted {
			s.discardStagedImages([]string{stagedImage})
		}
		return File{}, err
	}
	if previous.id != "" {
		s.publishTree(ctx, projectID, "removeEntity", previous.id, "upload")
	}
	s.publishTree(ctx, projectID, "reciveNewFile", parentID, linked, "upload", source, userID)
	return linked, nil
}

func linkedAttachmentType(name string, contents []byte, bibliography bool) (string, string) {
	if bibliography {
		return "file", "text/plain; charset=utf-8"
	}
	kind, contentType, _ := editorUploadType(name, contents)
	if kind == "image" {
		return kind, contentType
	}
	if kind == "doc" {
		return "file", "text/plain; charset=utf-8"
	}
	return "file", contentType
}

// LinkedSourceFile reads the source project under the caller's current membership.
func (s *Service) LinkedSourceFile(ctx context.Context, userID, projectID, value string) ([]byte, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := readRecord(ctx, tx, userID, projectID); err != nil {
		return nil, err
	}
	item, err := findPath(ctx, tx, projectID, strings.TrimPrefix(value, "/"))
	if err != nil {
		return nil, err
	}
	if item.kind == "doc" {
		var body string
		err := tx.QueryRowContext(ctx, `SELECT body FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, item.id).Scan(&body)
		return []byte(body), err
	}
	if item.kind != "file" {
		return nil, ErrInvalid
	}
	err = tx.QueryRowContext(ctx, `SELECT coalesce(e.asset,''),coalesce(a.git_hash,''),a.content,coalesce(a.image_object_id,'')
		FROM syntrofic_tex.project_entries e LEFT JOIN syntrofic_tex.project_attachments a ON a.project_id=e.project_id AND a.entry_id=e.id
		WHERE e.project_id=$1 AND e.id=$2`, projectID, item.id).
		Scan(&item.asset, &item.hash, &item.data, &item.imageObjectID)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return s.attachmentBytes(ctx, item)
}

func (s *Service) ReindexLinkedReferences(ctx context.Context, projectID, clientID string) {
	s.publishTree(ctx, projectID, "references:keys:updated", []string{}, true, clientID)
}
