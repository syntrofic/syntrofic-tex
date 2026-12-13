package projects

import (
	"context"
	"database/sql"
	"errors"
	"github.com/syntrofic/syntrofic-tex/backend/internal/objectid"
	"strings"
)

func (s *Service) modify(ctx context.Context, userID, projectID string, permitted func(string) bool, update func(*sql.Tx) error) error {
	if !objectid.Valid(projectID) {
		return ErrNotFound
	}
	if err := invalidOwner(userID); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var lockedID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.projects WHERE id = $1 AND deleted_at IS NULL FOR UPDATE`, projectID).Scan(&lockedID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	if err != nil {
		return err
	}
	var role string
	err = tx.QueryRowContext(ctx, `
		SELECT role FROM syntrofic_tex.project_members WHERE project_id = $1 AND user_id = $2
		AND syntrofic_tex.project_membership_active(project_id,user_id) FOR SHARE`, projectID, userID).
		Scan(&role)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrForbidden
	}
	if err != nil {
		return err
	}
	if !permitted(role) {
		return ErrForbidden
	}
	if err := update(tx); err != nil {
		return err
	}
	return tx.Commit()
}

func touchProject(ctx context.Context, tx *sql.Tx, projectID, userID string) error {
	_, err := tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects
		   SET last_updated = CURRENT_TIMESTAMP, last_updated_by = $2, revision = revision + 1
		 WHERE id = $1`, projectID, userID)
	return err
}

func setChangedEntryID(ctx context.Context, tx *sql.Tx, entryID string) error {
	_, err := tx.ExecContext(ctx, `SELECT set_config('syntrofic_tex.changed_entry_id', $1, true)`, entryID)
	return err
}

func folderID(ctx context.Context, tx *sql.Tx, projectID, parentID string) (string, error) {
	var result string
	var err error
	if parentID == "" {
		err = tx.QueryRowContext(ctx, `
			SELECT id FROM syntrofic_tex.project_entries WHERE project_id = $1 AND parent_id IS NULL`, projectID).
			Scan(&result)
	} else if objectid.Valid(parentID) {
		err = tx.QueryRowContext(ctx, `
			SELECT id FROM syntrofic_tex.project_entries
			 WHERE project_id = $1 AND id = $2 AND kind = 'folder'`, projectID, parentID).Scan(&result)
	} else {
		return "", ErrInvalid
	}
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return result, err
}

func (s *Service) addEntry(ctx context.Context, userID, projectID, parentID, kind, name string) (entry, error) {
	if !validEntryName(name) {
		return entry{}, ErrInvalid
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	var created entry
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		parent, err := folderID(ctx, tx, projectID, parentID)
		if err != nil {
			return err
		}
		var count int
		if err := tx.QueryRowContext(ctx, `
			SELECT count(*) FROM syntrofic_tex.project_entries WHERE project_id = $1`, projectID).Scan(&count); err != nil {
			return err
		}
		if count > maxProjectEntries {
			return ErrLimit
		}
		created = entry{id: id(), parentID: parent, kind: kind, name: name}
		var body any
		if kind == "doc" {
			body = ""
		}
		if err := insertEntry(ctx, tx, projectID, created.id, parent, kind, name, body, nil); err != nil {
			return err
		}
		if err := setChangedEntryID(ctx, tx, created.id); err != nil {
			return err
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err != nil {
		return entry{}, err
	}
	if kind == "folder" {
		s.publishTree(ctx, projectID, "reciveNewFolder", created.parentID,
			Folder{ID: created.id, Name: created.name, Folders: []Folder{}, Docs: []Document{}, Files: []File{}})
	} else {
		s.publishTree(ctx, projectID, "reciveNewDoc", created.parentID,
			Document{ID: created.id, Name: created.name})
	}
	return created, nil
}

func editableEntry(ctx context.Context, tx *sql.Tx, projectID, entryID, kind string) (string, error) {
	if !objectid.Valid(entryID) {
		return "", ErrNotFound
	}
	var parent sql.NullString
	err := tx.QueryRowContext(ctx, `
		SELECT parent_id FROM syntrofic_tex.project_entries WHERE project_id = $1 AND id = $2 AND kind = $3`,
		projectID, entryID, kind).Scan(&parent)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", err
	}
	if !parent.Valid {
		return "", ErrInvalid
	}
	return parent.String, nil
}

func (s *Service) renameEntry(ctx context.Context, userID, projectID, kind, entryID, name string) error {
	if !validEntryName(name) {
		return ErrInvalid
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		if _, err := editableEntry(ctx, tx, projectID, entryID, kind); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.project_entries SET name = $3 WHERE project_id = $1 AND id = $2`, projectID, entryID, name)
		if err != nil {
			return constraintError(err)
		}
		if err := setChangedEntryID(ctx, tx, entryID); err != nil {
			return err
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishTree(ctx, projectID, "reciveEntityRename", entryID, name)
	}
	return err
}

func (s *Service) moveEntry(ctx context.Context, userID, projectID, kind, entryID, destination string) error {
	if destination == "" {
		return ErrInvalid
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	moved := false
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		parent, err := editableEntry(ctx, tx, projectID, entryID, kind)
		if err != nil {
			return err
		}
		if _, err := folderID(ctx, tx, projectID, destination); err != nil {
			return err
		}
		if parent == destination {
			return nil
		}
		if kind == "folder" {
			var isCycle bool
			err := tx.QueryRowContext(ctx, `
				WITH RECURSIVE parents AS (
					SELECT id, parent_id
					  FROM syntrofic_tex.project_entries
					 WHERE project_id = $1 AND id = $2
					UNION
					SELECT e.id, e.parent_id
					  FROM syntrofic_tex.project_entries e JOIN parents a ON a.parent_id = e.id
					 WHERE e.project_id = $1
				)
				SELECT EXISTS(SELECT 1 FROM parents WHERE id = $3)`, projectID, destination, entryID).Scan(&isCycle)
			if err != nil {
				return err
			}
			if isCycle {
				return ErrInvalid
			}
		}
		_, err = tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.project_entries SET parent_id = $3 WHERE project_id = $1 AND id = $2`, projectID, entryID, destination)
		if err != nil {
			return constraintError(err)
		}
		moved = true
		if err := setChangedEntryID(ctx, tx, entryID); err != nil {
			return err
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil && moved {
		s.publishTree(ctx, projectID, "reciveEntityMove", entryID, destination)
	}
	return err
}

func (s *Service) deleteEntry(ctx context.Context, userID, projectID, kind, entryID string) error {
	unlock := s.lockTree(projectID)
	defer unlock()
	err := s.modify(ctx, userID, projectID, editorRole, func(tx *sql.Tx) error {
		if _, err := editableEntry(ctx, tx, projectID, entryID, kind); err != nil {
			if kind == "folder" && errors.Is(err, ErrInvalid) {
				return errRootFolder
			}
			return err
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM syntrofic_tex.project_entries WHERE project_id = $1 AND id = $2`, projectID, entryID); err != nil {
			return err
		}
		if kind != "folder" {
			if err := setChangedEntryID(ctx, tx, entryID); err != nil {
				return err
			}
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishTree(ctx, projectID, "removeEntity", entryID)
	}
	return err
}

func (s *Service) renameProject(ctx context.Context, userID, projectID, name string) error {
	normalized, err := projectName(name)
	if err != nil {
		return err
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	err = s.modify(ctx, userID, projectID, func(role string) bool { return role == "owner" }, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET name = $2 WHERE id = $1`, projectID, normalized)
		if err != nil {
			return err
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishTree(ctx, projectID, "projectNameUpdated", normalized)
	}
	return err
}

func (s *Service) setMemberState(ctx context.Context, userID, projectID, state string, value bool) error {
	return s.modify(ctx, userID, projectID, func(string) bool { return true }, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.project_members
			   SET archived = CASE WHEN $3 = 'archive' THEN $4 WHEN $4 THEN false ELSE archived END,
			       trashed = CASE WHEN $3 = 'trash' THEN $4 WHEN $4 THEN false ELSE trashed END
			 WHERE project_id = $1 AND user_id = $2`, projectID, userID, state, value)
		return err
	})
}

type settingsRequest struct {
	Compiler              *string `json:"compiler"`
	ImageName             *string `json:"imageName"`
	Png2PDF               *bool   `json:"png2pdf"`
	Name                  *string `json:"name"`
	RootDocID             *string `json:"rootDocId"`
	MainBibliographyDocID *string `json:"mainBibliographyDocId"`
	SpellCheckLanguage    *string `json:"spellCheckLanguage"`
	ReferenceFormat       *string `json:"referenceFormat"`
}

func (s *Service) updateSettings(ctx context.Context, userID, projectID string, input settingsRequest) error {
	return s.updateSettingsWithRootPath(ctx, userID, projectID, input, nil)
}

// SetEditorSettings applies project compilation settings from a project-scoped client.
func (s *Service) SetEditorSettings(ctx context.Context, userID, projectID string, compiler, image, rootPath, spellCheck *string) error {
	return s.updateSettingsWithRootPath(ctx, userID, projectID,
		settingsRequest{Compiler: compiler, ImageName: image, SpellCheckLanguage: spellCheck}, rootPath)
}

func (s *Service) updateSettingsWithRootPath(ctx context.Context, userID, projectID string, input settingsRequest, rootPath *string) error {
	if input.Name != nil {
		name, err := projectName(*input.Name)
		if err != nil {
			return err
		}
		input.Name = &name
	}
	if input.Compiler != nil {
		switch *input.Compiler {
		case "pdflatex", "latex", "xelatex", "lualatex":
		default:
			return ErrInvalid
		}
	}
	if input.ReferenceFormat != nil && *input.ReferenceFormat != "bibtex" && *input.ReferenceFormat != "biblatex" {
		return ErrInvalid
	}
	if value := input.SpellCheckLanguage; value != nil && (len(*value) > 255 || strings.IndexByte(*value, 0) >= 0) {
		return ErrInvalid
	}
	if input.ImageName != nil {
		name := strings.ToLower(*input.ImageName)
		profile, ok := s.compile.Resolve(name)
		if !ok || name != profile.Name {
			return ErrInvalid
		}
		input.ImageName = &profile.Name
	}
	canUpdate := func(role string) bool {
		if input.Name != nil {
			return role == "owner"
		}
		return editorRole(role)
	}
	unlock := s.lockTree(projectID)
	defer unlock()
	err := s.modify(ctx, userID, projectID, canUpdate, func(tx *sql.Tx) error {
		if rootPath != nil {
			rootDoc, err := findPath(ctx, tx, projectID, *rootPath)
			if err != nil {
				return err
			}
			if rootDoc.kind != "doc" {
				return ErrInvalid
			}
			input.RootDocID = &rootDoc.id
		}
		for _, id := range []*string{input.RootDocID, input.MainBibliographyDocID} {
			if id != nil {
				if _, err := editableEntry(ctx, tx, projectID, *id, "doc"); err != nil {
					return err
				}
			}
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE syntrofic_tex.projects
			   SET compiler = coalesce($2, compiler), image_name = coalesce($3, image_name),
			       png2pdf = coalesce($4, png2pdf), name = coalesce($5, name),
			       root_doc_id = coalesce($6, root_doc_id), main_bibliography_doc_id = coalesce($7, main_bibliography_doc_id),
			       spell_check_language = coalesce($8, spell_check_language), reference_format = coalesce($9, reference_format)
			 WHERE id = $1`, projectID, input.Compiler, input.ImageName, input.Png2PDF, input.Name, input.RootDocID,
			input.MainBibliographyDocID, input.SpellCheckLanguage, input.ReferenceFormat); err != nil {
			return err
		}
		return touchProject(ctx, tx, projectID, userID)
	})
	if err == nil {
		s.publishSettings(ctx, projectID, input)
	}
	return err
}

// ReadDocument returns the caller's authorized document content, version and role.
func (s *Service) ReadDocument(ctx context.Context, userID, projectID, docID string) (Document, error) {
	if err := invalidOwner(userID); err != nil {
		return Document{}, err
	}
	if !objectid.Valid(projectID) || !objectid.Valid(docID) {
		return Document{}, ErrNotFound
	}
	var document Document
	err := s.db.QueryRowContext(ctx, `
		SELECT e.id, e.name, e.body, e.version, m.role
		  FROM syntrofic_tex.project_entries e
		  JOIN syntrofic_tex.project_members m ON m.project_id = e.project_id AND m.user_id = $2
		       AND syntrofic_tex.project_membership_active(m.project_id,m.user_id)
		 WHERE e.project_id = $1 AND e.id = $3 AND e.kind = 'doc'`, projectID, userID, docID).
		Scan(&document.ID, &document.Name, &document.Content, &document.Version, &document.Role)
	if errors.Is(err, sql.ErrNoRows) {
		err = ErrNotFound
	}
	return document, err
}
