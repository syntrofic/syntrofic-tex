package projects

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
)

type projectRecord struct {
	id, name, rootDocID, mainBibliographyDocID, compiler, imageName, spellCheckLanguage, referenceFormat, role string
	png2pdf                                                                                                    bool
	legacyLinkEnabled, legacyMember                                                                            bool
	revision                                                                                                   int64
	owner                                                                                                      UserRef
}

type entry struct {
	id, parentID, kind, name, body, asset       string
	version                                     int64
	created                                     time.Time
	hash, contentType, imageObjectID            string
	byteSize                                    sql.NullInt64
	contentSHA256                               string
	data                                        []byte
	linked                                      *LinkedReference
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

func utf16Length(value string) int {
	length := 0
	for _, r := range value {
		length += utf16.RuneLen(r)
	}
	return length
}

func projectName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf16Length(name) > 150 || strings.ContainsAny(name, "/\\") || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", ErrInvalid
	}
	return name, nil
}

func validEntryName(name string) bool {
	return name != "" && strings.TrimSpace(name) != "" && name != "." && name != ".." &&
		utf16Length(name) < 150 && len(name) <= 255 &&
		!strings.ContainsAny(name, "/\\") && strings.IndexFunc(name, unicode.IsControl) < 0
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
