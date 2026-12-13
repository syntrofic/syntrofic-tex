package projects

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"path"
	"strings"
	"time"
	"unicode/utf8"
)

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
	if !objectid.Valid(fileID) {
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
