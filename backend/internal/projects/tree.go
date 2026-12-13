package projects

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"github.com/syntrofic/syntrofic-tex/backend/internal/pathutil"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

type projectRecord struct {
	id, name, rootDocID, mainBibliographyDocID, compiler, imageName, spellCheckLanguage, referenceFormat, role string
	png2pdf                                                                                                    bool
	legacyLinkEnabled, legacyMember                                                                            bool
	revision                                                                                                   int64
	owner                                                                                                      UserRef
}

type entry struct {
	id, parentID, kind, name, body, asset string
	version                               int64
	created                               time.Time
	hash, contentType, imageObjectID      string
	byteSize                              sql.NullInt64
	contentSHA256                         string
	data                                  []byte
	linked                                *LinkedReference
}

type Document struct {
	ID      string `json:"_id"`
	Name    string `json:"name"`
	Content string `json:"-"`
	Version int64  `json:"-"`
	Role    string `json:"-"`
}

type File struct {
	ID             string           `json:"_id"`
	Name           string           `json:"name"`
	Created        string           `json:"created"`
	Hash           string           `json:"hash"`
	LinkedFileData *LinkedReference `json:"linkedFileData,omitempty"`
}

type Folder struct {
	ID      string     `json:"_id"`
	Name    string     `json:"name"`
	Folders []Folder   `json:"folders"`
	Files   []File     `json:"fileRefs"`
	Docs    []Document `json:"docs"`
}

func id() string {
	return objectid.New()
}

func upstreamTimestamp(at time.Time) string {
	return at.UTC().Format("2006-01-02T15:04:05.000Z")
}

func invalidOwner(userID string) error {
	if !objectid.Valid(userID) {
		return ErrForbidden
	}
	return nil
}

var utf16Length = pathutil.UTF16Len

func projectName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf16Length(name) > 150 || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", ErrInvalid
	}
	return name, nil
}

func validEntryName(name string) bool {
	return pathutil.ValidEntryName(name)
}

func editorRole(role string) bool {
	return role == "owner" || role == "readAndWrite"
}

func insertEntry(ctx context.Context, tx *sql.Tx, projectID, entryID, parentID, kind, name string, body, asset any) error {
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_entries (project_id, id, parent_id, kind, name, body, asset)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, projectID, entryID, parentID, kind, name, body, asset)
	return constraintError(err)
}

func constraintError(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" && pg.ConstraintName == "project_entries_project_id_parent_id_name_key" {
		return ErrConflict
	}
	return err
}

func readRecord(ctx context.Context, tx interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, userID, projectID string) (projectRecord, error) {
	if !objectid.Valid(projectID) {
		return projectRecord{}, ErrNotFound
	}
	if err := invalidOwner(userID); err != nil {
		return projectRecord{}, err
	}
	var p projectRecord
	err := tx.QueryRowContext(ctx, `
		SELECT p.id, p.name, coalesce(p.root_doc_id, ''), coalesce(p.main_bibliography_doc_id, ''),
		       p.compiler, p.image_name, p.spell_check_language, p.reference_format, p.png2pdf, p.revision,
		       coalesce(m.role, ''), u.id, u.email, u.first_name, u.last_name,
		       coalesce(l.enabled,false), (lm.user_id IS NOT NULL OR g.user_id IS NOT NULL)
		  FROM syntrofic_tex.projects p
		  LEFT JOIN syntrofic_tex.project_members m ON m.project_id = p.id AND m.user_id = $2
		       AND syntrofic_tex.project_membership_active(p.id,m.user_id)
		  LEFT JOIN syntrofic_tex.project_legacy_links l ON l.project_id=p.id
		  LEFT JOIN syntrofic_tex.project_legacy_members lm ON lm.project_id=p.id AND lm.user_id=$2
		  LEFT JOIN syntrofic_tex.project_guest_grants g ON g.project_id=p.id AND g.user_id=m.user_id
		  JOIN syntrofic_tex.users u ON u.id = p.owner_id
		 WHERE p.id = $1 AND p.deleted_at IS NULL`, projectID, userID).Scan(
		&p.id, &p.name, &p.rootDocID, &p.mainBibliographyDocID, &p.compiler, &p.imageName, &p.spellCheckLanguage,
		&p.referenceFormat, &p.png2pdf, &p.revision, &p.role, &p.owner.ID, &p.owner.Email, &p.owner.FirstName, &p.owner.LastName,
		&p.legacyLinkEnabled, &p.legacyMember,
	)
	if err != nil {
		return projectRecord{}, notFound(err)
	}
	if p.role == "" {
		return projectRecord{}, ErrForbidden
	}
	return p, nil
}

type entryReadMode int

const (
	readEntriesMeta entryReadMode = iota
	readEntriesText
	readEntriesCompile
	readEntriesFull
)

func readEntries(ctx context.Context, tx *sql.Tx, projectID string, mode entryReadMode) (string, map[string][]entry, error) {
	body, content := "''", "NULL::bytea"
	switch mode {
	case readEntriesText:
		body = "coalesce(e.body, '')"
	case readEntriesCompile:
		body = "coalesce(e.body, '')"
		content = "CASE WHEN a.image_object_id IS NULL THEN a.content ELSE NULL::bytea END"
	case readEntriesFull:
		body = "coalesce(e.body, '')"
		content = "a.content"
	}
	query := `
		SELECT e.id, coalesce(e.parent_id, ''), e.kind, e.name, ` + body + `, coalesce(e.asset, ''), e.version,
		       e.created_at, coalesce(a.git_hash, ''), coalesce(a.content_type, ''), coalesce(a.image_object_id, ''), ` + content + `,
		       a.byte_size, coalesce(a.content_sha256, ''), e.linked_reference
		  FROM syntrofic_tex.project_entries e
		  LEFT JOIN syntrofic_tex.project_attachments a ON a.project_id = e.project_id AND a.entry_id = e.id
		 WHERE e.project_id = $1
		 ORDER BY e.created_at, e.name COLLATE "C", e.id`
	rows, err := tx.QueryContext(ctx, query, projectID)
	if err != nil {
		return "", nil, err
	}
	defer rows.Close()
	var rootID string
	children := make(map[string][]entry)
	for rows.Next() {
		var item entry
		var linked []byte
		if err := rows.Scan(&item.id, &item.parentID, &item.kind, &item.name, &item.body, &item.asset, &item.version, &item.created, &item.hash, &item.contentType, &item.imageObjectID, &item.data, &item.byteSize, &item.contentSHA256, &linked); err != nil {
			return "", nil, err
		}
		if len(linked) != 0 {
			if err := json.Unmarshal(linked, &item.linked); err != nil {
				return "", nil, err
			}
		}
		if item.parentID == "" {
			rootID = item.id
		} else {
			children[item.parentID] = append(children[item.parentID], item)
		}
	}
	if err := rows.Err(); err != nil {
		return "", nil, err
	}
	if rootID == "" {
		return "", nil, errors.New("project root folder missing")
	}
	return rootID, children, nil
}

func stringPointer(value string) *string {
	if value == "" {
		return nil
	}
	return &value
}

func fileView(item entry) (File, error) {
	hash := item.hash
	if item.asset != uploadedAsset {
		_, bundledHash, err := builtinFile(item.asset)
		if err != nil {
			return File{}, err
		}
		hash = bundledHash
	}
	if hash == "" {
		return File{}, errors.New("missing file hash")
	}
	return File{item.id, item.name, upstreamTimestamp(item.created), hash, item.linked}, nil
}

func buildFolder(children map[string][]entry, id, name string) (Folder, error) {
	folder := Folder{ID: id, Name: name, Folders: []Folder{}, Files: []File{}, Docs: []Document{}}
	for _, item := range children[id] {
		switch item.kind {
		case "folder":
			nested, err := buildFolder(children, item.id, item.name)
			if err != nil {
				return Folder{}, err
			}
			folder.Folders = append(folder.Folders, nested)
		case "file":
			file, err := fileView(item)
			if err != nil {
				return Folder{}, err
			}
			folder.Files = append(folder.Files, file)
		case "doc":
			folder.Docs = append(folder.Docs, Document{ID: item.id, Name: item.name})
		}
	}
	return folder, nil
}

type EntityPath struct {
	Path string `json:"path"`
	Type string `json:"type"`
}

type locatedEntry struct {
	entry
	path string
}

func walkEntries(rootID string, children map[string][]entry) []locatedEntry {
	files := []locatedEntry{}
	var appendChildren func(string, string)
	appendChildren = func(parent, prefix string) {
		for _, item := range children[parent] {
			filename := path.Join(prefix, item.name)
			if item.kind == "folder" {
				appendChildren(item.id, filename)
				continue
			}
			files = append(files, locatedEntry{item, filename})
		}
	}
	appendChildren(rootID, "")
	slices.SortFunc(files, func(a, b locatedEntry) int { return strings.Compare(a.path, b.path) })
	return files
}

func (s *Service) entities(ctx context.Context, userID, projectID string) ([]EntityPath, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := readRecord(ctx, tx, userID, projectID); err != nil {
		return nil, err
	}
	rootID, children, err := readEntries(ctx, tx, projectID, readEntriesMeta)
	if err != nil {
		return nil, err
	}
	files := walkEntries(rootID, children)
	result := make([]EntityPath, 0, len(files))
	for _, file := range files {
		result = append(result, EntityPath{"/" + file.path, file.kind})
	}
	return result, tx.Commit()
}

type projectEventLock struct {
	mu   sync.Mutex
	refs int
}

type treeEvents struct {
	publish    func(context.Context, string, string, ...any)
	replaceDoc func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)
	mu         sync.Mutex
	locks      map[string]*projectEventLock
}

// ConfigureTreeEvents connects committed project mutations to the editor room.
// Configure it before serving project requests.
func (s *Service) ConfigureTreeEvents(publish func(context.Context, string, string, ...any)) {
	s.tree.publish = publish
}

// ConfigureUploadDocumentWriter makes editor uploads join the same CRDT
// transaction as live document edits. Configure it before serving requests.
func (s *Service) ConfigureUploadDocumentWriter(replace func(context.Context, *sql.Tx, string, string, string, string) (UploadedDocument, error)) {
	s.tree.replaceDoc = replace
}

// LockProjectEvents shares upload and WebSocket commit ordering.
func (s *Service) LockProjectEvents(projectID string) func() {
	return s.lockTree(projectID)
}

// Lock across commit and publish so one process sends dependent tree mutations
// (such as creating a parent and moving a file into it) in commit order,
// isolated per projectID so unrelated projects never contend.
func (s *Service) lockTree(projectID string) func() {
	s.tree.mu.Lock()
	if s.tree.locks == nil {
		s.tree.locks = make(map[string]*projectEventLock)
	}
	entry := s.tree.locks[projectID]
	if entry == nil {
		entry = &projectEventLock{}
		s.tree.locks[projectID] = entry
	}
	entry.refs++
	s.tree.mu.Unlock()

	entry.mu.Lock()
	var once sync.Once
	return func() {
		once.Do(func() {
			entry.mu.Unlock()
			s.tree.mu.Lock()
			entry.refs--
			if entry.refs == 0 {
				delete(s.tree.locks, projectID)
			}
			s.tree.mu.Unlock()
		})
	}
}

func (s *Service) publishTree(ctx context.Context, projectID, event string, args ...any) {
	if s.tree.publish == nil {
		return
	}
	send, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	s.tree.publish(send, projectID, event, args...)
}

func (s *Service) publishSettings(ctx context.Context, projectID string, settings settingsRequest) {
	events := []struct {
		name  string
		value *string
	}{
		{"projectNameUpdated", settings.Name},
		{"compilerUpdated", settings.Compiler},
		{"imageNameUpdated", settings.ImageName},
		{"rootDocUpdated", settings.RootDocID},
		{"mainBibliographyDocUpdated", settings.MainBibliographyDocID},
		{"spellCheckLanguageUpdated", settings.SpellCheckLanguage},
		{"referenceFormatUpdated", settings.ReferenceFormat},
	}
	for _, event := range events {
		if event.value != nil {
			s.publishTree(ctx, projectID, event.name, *event.value)
		}
	}
	if settings.Png2PDF != nil {
		s.publishTree(ctx, projectID, "png2pdfUpdated", *settings.Png2PDF)
	}
}

var ErrTrackingDisabled = errors.New("Track changes is off for this project")

func relativeTreePath(value string) ([]string, error) {
	if len(value) > 4096 || !utf8.ValidString(value) {
		return nil, ErrInvalid
	}
	parts := strings.Split(value, "/")
	if len(parts) > maxImportDepth {
		return nil, ErrInvalid
	}
	for _, part := range parts {
		if !validEntryName(part) {
			return nil, ErrInvalid
		}
	}
	return parts, nil
}

func findPath(ctx context.Context, tx *sql.Tx, projectID, value string) (entry, error) {
	parts, err := relativeTreePath(value)
	if err != nil {
		return entry{}, err
	}
	parent, err := folderID(ctx, tx, projectID, "")
	if err != nil {
		return entry{}, err
	}
	for i, part := range parts {
		child, err := lookupUploadChild(ctx, tx, projectID, parent, part)
		if err != nil {
			return entry{}, err
		}
		if child.id == "" {
			return entry{}, ErrNotFound
		}
		if i == len(parts)-1 {
			return child, nil
		}
		if child.kind != "folder" {
			return entry{}, ErrNotFound
		}
		parent = child.id
	}
	return entry{}, ErrInvalid
}

func (s *Service) ReadTextAtPath(ctx context.Context, userID, projectID, value string) (string, error) {
	return postgres.WithReadTx(ctx, s.db, func(tx *sql.Tx) (string, error) {
		if _, err := readRecord(ctx, tx, userID, projectID); err != nil {
			return "", err
		}
		item, err := findPath(ctx, tx, projectID, value)
		if err != nil {
			return "", err
		}
		if item.kind != "doc" {
			return "", ErrInvalid
		}
		var body string
		err = tx.QueryRowContext(ctx, `SELECT body FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, item.id).Scan(&body)
		return body, err
	})
}

// TextReplacement materializes a live edit in the same transaction as the tree update.
type TextReplacement func(context.Context, *sql.Tx, string, string, string, string, bool) (UploadedDocument, error)

func (s *Service) WriteTextAtPath(ctx context.Context, userID, projectID, value string, create, track bool,
	change func(string) (string, error), replace TextReplacement) error {
	parts, err := relativeTreePath(value)
	if err != nil {
		return err
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	var folders []uploadFolder
	var previous, written entry
	var replacement UploadedDocument
	err = s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		var err error
		if _, err := tx.ExecContext(ctx, `SELECT set_config('syntrofic_tex.history_origin', '{"kind":"git-bridge"}', true)`); err != nil {
			return err
		}
		if !create {
			previous, err = findPath(ctx, tx, projectID, value)
			if err != nil {
				return err
			}
		} else {
			parent, count, err := preparePathFolders(ctx, tx, projectID, parts[:len(parts)-1], &folders)
			if err != nil {
				return err
			}
			previous, err = lookupUploadChild(ctx, tx, projectID, parent, parts[len(parts)-1])
			if err != nil {
				return err
			}
			if previous.id == "" && count+len(folders) >= maxProjectEntries+1 {
				return ErrLimit
			}
		}
		if previous.id != "" && previous.kind != "doc" {
			return ErrInvalid
		}
		if track && previous.id != "" {
			features, err := accountfeatures.ForProject(ctx, tx, projectID, s.compile.CompileTimeoutSeconds())
			if err != nil {
				return notFound(err)
			}
			if !features.TrackChanges {
				return ErrTrackingDisabled
			}
		}
		var before string
		if previous.id != "" {
			if err := tx.QueryRowContext(ctx, `SELECT body FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, previous.id).Scan(&before); err != nil {
				return err
			}
		}
		after, err := change(before)
		if err != nil {
			return err
		}
		if !utf8.ValidString(after) || strings.IndexByte(after, 0) >= 0 || utf16Length(after) >= maxEditableChars {
			return ErrInvalid
		}
		if previous.id != "" {
			written = previous
			replacement, err = replace(ctx, tx, projectID, previous.id, userID, after, track)
			return err
		}
		written = entry{id: id(), parentID: previous.parentID, kind: "doc", name: previous.name}
		if err := insertEntry(ctx, tx, projectID, written.id, written.parentID, "doc", written.name, after, nil); err != nil {
			return err
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		replacement.Source = "git-bridge"
		s.publishUpload(ctx, projectID, userID, folders, previous, written, replacement)
	}
	return err
}

func preparePathFolders(ctx context.Context, tx *sql.Tx, projectID string, parts []string, folders *[]uploadFolder) (string, int, error) {
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM syntrofic_tex.project_entries WHERE project_id=$1`, projectID).Scan(&count); err != nil {
		return "", 0, err
	}
	root, err := folderID(ctx, tx, projectID, "")
	if err != nil {
		return "", 0, err
	}
	parent, created, err := ensureUploadFolders(ctx, tx, projectID, root, parts, count)
	*folders = created
	return parent, count, err
}

func (s *Service) MakeFolderAtPath(ctx context.Context, userID, projectID, value string) error {
	parts, err := relativeTreePath(value)
	if err != nil {
		return err
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	var folders []uploadFolder
	err = s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		if _, _, err := preparePathFolders(ctx, tx, projectID, parts, &folders); err != nil {
			return err
		}
		if len(folders) == 0 {
			return ErrConflict
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishPathFolders(ctx, projectID, userID, folders)
	}
	return err
}

func (s *Service) MoveEntryAtPath(ctx context.Context, userID, projectID, from, to string) error {
	parts, err := relativeTreePath(to)
	if err != nil {
		return err
	}
	if strings.HasPrefix(to, from+"/") {
		return ErrInvalid
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	var item entry
	var folders []uploadFolder
	var parent string
	name := path.Base(to)
	err = s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		var err error
		item, err = findPath(ctx, tx, projectID, from)
		if err != nil {
			return err
		}
		parent, _, err = preparePathFolders(ctx, tx, projectID, parts[:len(parts)-1], &folders)
		if err != nil {
			return err
		}
		if parent == item.parentID && name == item.name {
			return ErrConflict
		}
		_, err = tx.ExecContext(ctx, `UPDATE syntrofic_tex.project_entries SET parent_id=$3,name=$4 WHERE project_id=$1 AND id=$2`, projectID, item.id, parent, name)
		if err != nil {
			return constraintError(err)
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishPathFolders(ctx, projectID, userID, folders)
		if parent != item.parentID {
			s.publishTree(ctx, projectID, "reciveEntityMove", item.id, parent)
		}
		if name != item.name {
			s.publishTree(ctx, projectID, "reciveEntityRename", item.id, name)
		}
	}
	return err
}

func (s *Service) DeleteEntryAtPath(ctx context.Context, userID, projectID, value string) error {
	unlock := s.lockTree(projectID)
	defer unlock()
	var item entry
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		var err error
		item, err = findPath(ctx, tx, projectID, value)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM syntrofic_tex.project_entries WHERE project_id=$1 AND id=$2`, projectID, item.id); err != nil {
			return err
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishTree(ctx, projectID, "removeEntity", item.id, "git-bridge")
	}
	return err
}

func (s *Service) publishPathFolders(ctx context.Context, projectID, userID string, folders []uploadFolder) {
	for _, folder := range folders {
		s.publishTree(ctx, projectID, "reciveNewFolder", folder.parent, folder.folder, userID)
	}
}
