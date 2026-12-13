package history

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collab"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type restoreInput struct {
	Version *int64 `json:"version"`
	Path    string `json:"pathname"`
}

type restoredEntry struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Path string `json:"path,omitempty"`
}

type restoreOrigin struct {
	Kind      string `json:"kind"`
	Path      string `json:"path,omitempty"`
	Version   int64  `json:"version"`
	Timestamp string `json:"timestamp"`
}

type projectEvent struct {
	name string
	args []any
}

type restoration struct {
	service *Service
	access  projectAccess
	current snapshot
	target  snapshot
	result  map[string]entry
	origin  restoreOrigin
	events  []projectEvent
	review  map[string]collab.HistoryReviewRanges
}

func (s *Service) beginRestore(ctx context.Context, tx *sql.Tx, access projectAccess, version int64) (*restoration, error) {
	current, err := readSnapshot(ctx, tx, access.id, access.version)
	if err != nil {
		return nil, err
	}
	target := current
	if version != access.version {
		target, err = readSnapshot(ctx, tx, access.id, version)
		if err != nil {
			return nil, err
		}
	}
	return &restoration{service: s, access: access, current: current, target: target, result: maps.Clone(current.byPath),
		origin: restoreOrigin{Version: version, Timestamp: timestamp(target.changed)}}, nil
}

func (s *Service) restoreFile(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	if !canWrite(access.role) {
		return projects.ErrForbidden
	}
	var input restoreInput
	if err := decodeJSON(w, r, &input); err != nil {
		return err
	}
	if input.Version == nil || *input.Version < 0 || !validPath(input.Path) {
		return projects.ErrInvalid
	}
	visibleEarliest, err := earliestVisibleVersion(r.Context(), tx, access, false)
	if err != nil {
		return err
	}
	if *input.Version < visibleEarliest {
		return projects.ErrForbidden
	}

	result, err := s.restoreFileVersion(r.Context(), tx, access, *input.Version, input.Path, strings.HasSuffix(r.URL.Path, "/restore_file"))
	if err != nil {
		return err
	}
	sendJSON(w, result)
	return nil
}

func (s *Service) restoreFileVersion(ctx context.Context, tx *sql.Tx, access projectAccess, version int64, pathname string, deletedFile bool) (restoredEntry, error) {
	restore, err := s.beginRestore(ctx, tx, access, version)
	if err != nil {
		return restoredEntry{}, err
	}
	prior := restore.target.byPath[pathname]
	if prior.kind != "doc" && prior.kind != "file" {
		return restoredEntry{}, projects.ErrNotFound
	}
	restore.origin.Kind, restore.origin.Path = "file-restore", pathname
	if deletedFile && prior.linked != nil {
		// The legacy restore-deleted-file route runs the normal file importer
		// on the downloaded bytes. Reverting a linked file uses its metadata.
		data, err := s.fileBytes(ctx, tx, access.id, prior)
		if err != nil {
			return restoredEntry{}, err
		}
		prior.linked = nil
		if text, editable := projects.EditableUploadText(path.Base(pathname), data); editable {
			prior.kind, prior.body = "doc", text
		}
	}
	if !deletedFile && prior.kind == "doc" {
		restore.review, err = collab.ReadHistoryReviewRanges(ctx, tx, access.id, version, prior.id)
		if err != nil {
			return restoredEntry{}, err
		}
	}

	targetPath, parent := pathname, path.Dir(pathname)
	if parent == "." {
		parent = ""
	}
	folder, err := restore.ensureFolder(ctx, tx, parent)
	if err != nil {
		return restoredEntry{}, err
	}
	selected := restore.current.byPath[targetPath]
	if deletedFile && selected.id != "" {
		targetPath = restore.availablePath(parent, path.Base(pathname))
	} else if selected.kind == "folder" {
		return restoredEntry{}, projects.ErrConflict
	} else if selected.id != "" {
		if err := restore.remove(ctx, tx, selected); err != nil {
			return restoredEntry{}, err
		}
	}
	added, err := restore.add(ctx, tx, prior, folder.id, targetPath)
	if err != nil {
		return restoredEntry{}, err
	}
	root, bibliography := restore.current.rootDocument, restore.current.bibliography
	if targetPath == pathname && added.kind == "doc" {
		if selected.id != "" && selected.id == root || root == "" && prior.id == restore.target.rootDocument {
			root = added.id
		}
		if selected.id != "" && selected.id == bibliography || bibliography == "" && prior.id == restore.target.bibliography {
			bibliography = added.id
		}
	} else if targetPath == pathname && added.kind == "file" {
		if selected.id != "" && selected.id == root {
			root = ""
		}
		if selected.id != "" && selected.id == bibliography {
			bibliography = ""
		}
	}
	if err := restore.commit(ctx, tx, root, bibliography); err != nil {
		return restoredEntry{}, err
	}
	s.publishRestoration(ctx, restore)
	return restoredEntry{ID: added.id, Type: added.kind}, nil
}

func (s *Service) restoreProject(w http.ResponseWriter, r *http.Request, tx *sql.Tx, access projectAccess) error {
	if !canWrite(access.role) {
		return projects.ErrForbidden
	}
	var input restoreInput
	if err := decodeJSON(w, r, &input); err != nil {
		return err
	}
	if input.Version == nil || *input.Version < 0 {
		return projects.ErrInvalid
	}
	visibleEarliest, err := earliestVisibleVersion(r.Context(), tx, access, false)
	if err != nil {
		return err
	}
	if *input.Version < visibleEarliest {
		return projects.ErrForbidden
	}

	result, err := s.restoreProjectVersion(r.Context(), tx, access, *input.Version)
	if err != nil {
		return err
	}
	sendJSON(w, result)
	return nil
}

func (s *Service) restoreProjectVersion(ctx context.Context, tx *sql.Tx, access projectAccess, version int64) ([]restoredEntry, error) {
	restore, err := s.beginRestore(ctx, tx, access, version)
	if err != nil {
		return nil, err
	}
	restore.origin.Kind = "project-restore"
	restore.review, err = collab.ReadHistoryReviewRanges(ctx, tx, access.id, version, "")
	if err != nil {
		return nil, err
	}
	if err := restore.removeObstructions(ctx, tx); err != nil {
		return nil, err
	}
	var extras []string
	for pathname := range restore.result {
		if pathname != "" && restore.target.byPath[pathname].id == "" {
			extras = append(extras, pathname)
		}
	}
	if err := restore.removePaths(ctx, tx, extras); err != nil {
		return nil, err
	}

	result := []restoredEntry{}
	var root, bibliography string
	for _, pathname := range slices.Sorted(maps.Keys(restore.target.byPath)) {
		if pathname == "" {
			continue
		}
		prior := restore.target.byPath[pathname]
		current := restore.result[pathname]
		if current.id != "" && (current.kind == "doc" || !equivalent(current, prior)) {
			if err := restore.remove(ctx, tx, current); err != nil {
				return nil, err
			}
			current = entry{}
		}
		if current.id == "" {
			parent := path.Dir(pathname)
			if parent == "." {
				parent = ""
			}
			current, err = restore.add(ctx, tx, prior, restore.result[parent].id, pathname)
			if err != nil {
				return nil, err
			}
		}
		if current.kind != "folder" {
			result = append(result, restoredEntry{ID: current.id, Type: current.kind, Path: pathname})
		}
		if prior.id == restore.target.rootDocument {
			root = current.id
		}
		if prior.id == restore.target.bibliography {
			bibliography = current.id
		}
	}
	if err := restore.commit(ctx, tx, root, bibliography); err != nil {
		return nil, err
	}
	s.publishRestoration(ctx, restore)
	return result, nil
}

func equivalent(current, prior entry) bool {
	return current.kind == prior.kind && current.body == prior.body && current.asset == prior.asset &&
		current.hash == prior.hash && current.imageObject == prior.imageObject && sameLinkedReference(current.linked, prior.linked)
}

func sameLinkedReference(a, b *projects.LinkedReference) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func (r *restoration) removeObstructions(ctx context.Context, tx *sql.Tx) error {
	blocked := map[string]bool{}
	for pathname, current := range r.current.byPath {
		if prior := r.target.byPath[pathname]; prior.id != "" && prior.kind != current.kind {
			blocked[pathname] = true
		}
	}
	var remove []string
	for pathname := range r.current.byPath {
		for element := pathname; element != "" && element != "."; element = path.Dir(element) {
			if blocked[element] {
				remove = append(remove, pathname)
				break
			}
		}
	}
	return r.removePaths(ctx, tx, remove)
}

func (r *restoration) removePaths(ctx context.Context, tx *sql.Tx, paths []string) error {
	// Descendants are removed before folders so the live editor and database
	// see the same tree as each event is applied.
	slices.SortFunc(paths, func(a, b string) int {
		if difference := strings.Count(b, "/") - strings.Count(a, "/"); difference != 0 {
			return difference
		}
		return strings.Compare(a, b)
	})
	for _, pathname := range paths {
		if err := r.remove(ctx, tx, r.result[pathname]); err != nil {
			return err
		}
	}
	return nil
}

func (r *restoration) availablePath(parent, filename string) string {
	extension := path.Ext(filename)
	stem := strings.TrimSuffix(filename, extension)
	suffix := " (Restored on " + time.Now().UTC().Format("2 Jan 06 15:04:05") + ")"
	for attempt := 0; ; attempt++ {
		duplicate := ""
		if attempt != 0 {
			duplicate = " " + strconv.Itoa(attempt+1)
		}
		name := shorten(stem, 255-len(suffix)-len(duplicate)-len(extension)) + suffix + duplicate + extension
		if len(name) > 255 {
			name = shorten(filename, 255-len(suffix)-len(duplicate)) + suffix + duplicate
		}
		if candidate := path.Join(parent, name); r.result[candidate].id == "" {
			return candidate
		}
	}
}

func shorten(value string, limit int) string {
	if limit < 0 {
		return ""
	}
	if len(value) > limit {
		for limit > 0 && !utf8.RuneStart(value[limit]) {
			limit--
		}
		return value[:limit]
	}
	return value
}

func (r *restoration) ensureFolder(ctx context.Context, tx *sql.Tx, pathname string) (entry, error) {
	if current := r.result[pathname]; current.kind == "folder" {
		return current, nil
	} else if current.id != "" || pathname == "" {
		return entry{}, projects.ErrConflict
	}
	parent := path.Dir(pathname)
	if parent == "." {
		parent = ""
	}
	folder, err := r.ensureFolder(ctx, tx, parent)
	if err != nil {
		return entry{}, err
	}
	return r.add(ctx, tx, entry{kind: "folder"}, folder.id, pathname)
}

func (r *restoration) remove(ctx context.Context, tx *sql.Tx, item entry) error {
	if err := projects.DeleteEntryTx(ctx, tx, r.access.id, item.id); err != nil {
		return err
	}
	delete(r.result, item.pathname)
	r.events = append(r.events, projectEvent{"removeEntity", []any{item.id, r.origin}})
	return nil
}

func (r *restoration) add(ctx context.Context, tx *sql.Tx, prior entry, parentID, pathname string) (entry, error) {
	created := prior
	created.id, created.parent, created.name, created.pathname = newID(), parentID, path.Base(pathname), pathname
	var linked []byte
	if created.linked != nil {
		var err error
		linked, err = json.Marshal(created.linked)
		if err != nil {
			return entry{}, err
		}
	}
	var attachment *projects.RestoredAttachment
	if prior.kind == "file" && prior.hash != "" {
		byteSize := prior.byteLength
		contentSHA256 := prior.contentSHA256
		if (!byteSize.Valid || contentSHA256 == "") && prior.imageObject != "" && r.service != nil && r.service.attachments != nil {
			if data, err := r.service.fileBytes(ctx, tx, r.access.id, prior); err == nil {
				byteSize = sql.NullInt64{Int64: int64(len(data)), Valid: true}
				sum := sha256.Sum256(data)
				contentSHA256 = hex.EncodeToString(sum[:])
			}
		}
		var gitHash, contentType string
		var content []byte
		var imageObjectID sql.NullString
		var storedByteSize sql.NullInt64
		var storedSHA256 sql.NullString
		if err := tx.QueryRowContext(ctx, `
			SELECT git_hash, content_type, content, image_object_id, byte_size, content_sha256
			  FROM syntrofic_tex.history_entries
			 WHERE (project_id, entry_id, since_version) = ($1, $2, $3)`,
			r.access.id, prior.id, prior.since).Scan(&gitHash, &contentType, &content, &imageObjectID, &storedByteSize, &storedSHA256); err != nil {
			return entry{}, err
		}
		if !byteSize.Valid {
			if storedByteSize.Valid {
				byteSize = storedByteSize
			} else if content != nil {
				byteSize = sql.NullInt64{Int64: int64(len(content)), Valid: true}
			}
		}
		if contentSHA256 == "" {
			if storedSHA256.String != "" {
				contentSHA256 = storedSHA256.String
			} else if content != nil {
				sum := sha256.Sum256(content)
				contentSHA256 = hex.EncodeToString(sum[:])
			}
		}
		attachment = &projects.RestoredAttachment{
			EntryID:       created.id,
			GitHash:       gitHash,
			ContentType:   contentType,
			Content:       content,
			ImageObjectID: imageObjectID.String,
			ByteSize:      byteSize,
			ContentSHA256: contentSHA256,
		}
	}
	createdAt, err := projects.InsertRestoredEntryTx(ctx, tx, r.access.id, projects.RestoredEntry{
		ID:       created.id,
		ParentID: parentID,
		Kind:     created.kind,
		Name:     created.name,
		HasBody:  created.kind == "doc",
		Body:     created.body,
		HasAsset: created.kind == "file",
		Asset:    created.asset,
		Linked:   linked,
	}, attachment)
	if err != nil {
		return entry{}, err
	}
	created.created = createdAt
	r.result[pathname] = created
	switch created.kind {
	case "folder":
		folder := projects.Folder{ID: created.id, Name: created.name, Folders: []projects.Folder{},
			Files: []projects.File{}, Docs: []projects.Document{}}
		r.events = append(r.events, projectEvent{"reciveNewFolder", []any{parentID, folder, r.access.userID}})
	case "doc":
		threads, err := collab.RestoreDocument(ctx, tx, r.access.id, created.id, r.access.userID, created.body, r.review[prior.id])
		if err != nil {
			return entry{}, err
		}
		if len(threads) > 0 {
			r.events = append(r.events, projectEvent{"new-comment-threads", []any{threads}})
		}
		doc := projects.Document{ID: created.id, Name: created.name}
		r.events = append(r.events, projectEvent{"reciveNewDoc", []any{parentID, doc, r.origin, r.access.userID}})
	case "file":
		file := projects.File{ID: created.id, Name: created.name, Created: timestamp(created.created), Hash: created.hash, LinkedFileData: created.linked}
		r.events = append(r.events, projectEvent{"reciveNewFile", []any{parentID, file, r.origin, created.linked, r.access.userID}})
	}
	return created, nil
}

func (r *restoration) commit(ctx context.Context, tx *sql.Tx, root, bibliography string) error {
	origin, err := json.Marshal(r.origin)
	if err != nil {
		return err
	}
	if err := projects.CommitTreeRestoreTx(ctx, tx, r.access.id, r.access.userID, string(origin), root, bibliography); err != nil {
		return err
	}
	if root != r.current.rootDocument {
		var id *string
		if root != "" {
			id = &root
		}
		r.events = append(r.events, projectEvent{"rootDocUpdated", []any{id}})
	}
	if bibliography != r.current.bibliography {
		var id *string
		if bibliography != "" {
			id = &bibliography
		}
		r.events = append(r.events, projectEvent{"mainBibliographyDocUpdated", []any{id}})
	}
	return tx.Commit()
}

func (s *Service) publishRestoration(ctx context.Context, restore *restoration) {
	if s.publish == nil {
		return
	}
	for _, event := range restore.events {
		s.publish(ctx, restore.access.id, event.name, event.args...)
	}
}
