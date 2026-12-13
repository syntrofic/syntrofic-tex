package projects

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"io"
	"path"
	"slices"
	"strings"
	"time"
)

func snapshotFolders(rootID string, children map[string][]entry) []string {
	var folders []string
	var walk func(string, string)
	walk = func(parent, prefix string) {
		for _, item := range children[parent] {
			if item.kind == "folder" {
				folder := path.Join(prefix, item.name)
				folders = append(folders, folder)
				walk(item.id, folder)
			}
		}
	}
	walk(rootID, "")
	slices.Sort(folders)
	return folders
}

// WriteSnapshotZIP archives a stored project snapshot, including empty folders.
// Images are resolved from their immutable references using the private store.
func (s *Service) WriteSnapshotZIP(ctx context.Context, destination io.Writer, snapshot Snapshot) error {
	writer := zip.NewWriter(destination)
	for _, folder := range snapshot.Folders {
		if _, err := writer.Create(folder + "/"); err != nil {
			return err
		}
	}
	for _, file := range snapshot.Files {
		if err := ctx.Err(); err != nil {
			return err
		}
		data := file.Content
		if file.Image != nil {
			var err error
			data, err = s.ResolveImage(ctx, file)
			if err != nil {
				return err
			}
		}
		entry, err := writer.Create(file.Path)
		if err != nil {
			return err
		}
		if _, err := entry.Write(data); err != nil {
			return err
		}
	}
	return writer.Close()
}

// CreateFromTemplate copies a server-validated published project snapshot into
// a new private project, with a new entry and owner membership for each copy.
func (s *Service) CreateFromTemplate(ctx context.Context, userID, name, language string, snapshot Snapshot) (string, error) {
	return s.CreateFromTemplateLoader(ctx, userID, func(*sql.Tx) (string, string, Snapshot, error) {
		return name, language, snapshot, nil
	})
}

// CreateFromTemplateLoader creates a new private project from a template loaded
// inside the same PostgreSQL transaction (allowing FOR SHARE locks on templates
// so concurrent retirement cannot delete shared image objects mid-copy).
func (s *Service) CreateFromTemplateLoader(
	ctx context.Context,
	userID string,
	load func(*sql.Tx) (name, language string, snapshot Snapshot, err error),
) (string, error) {
	if err := invalidOwner(userID); err != nil {
		return "", err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer tx.Rollback()
	var owner string
	err = tx.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.users WHERE id=$1 AND NOT suspended FOR UPDATE`, userID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrForbidden
	}
	if err != nil {
		return "", err
	}
	name, language, snapshot, err := load(tx)
	if err != nil {
		return "", err
	}
	name, err = projectName(name)
	if err != nil {
		return "", err
	}

	projectID, rootID := id(), id()
	if err := s.createEmptyTree(ctx, tx, userID, name, projectID, rootID); err != nil {
		return "", err
	}
	name, err = uniqueImportName(ctx, tx, userID, projectID, name)
	if err != nil {
		return "", err
	}
	folders := map[string]string{".": rootID}
	ensureFolder := func(folder string) (string, error) {
		if entryID, ok := folders[folder]; ok {
			return entryID, nil
		}
		parts, err := archivePath(folder, true)
		if err != nil || strings.Join(parts, "/") != folder {
			return "", ErrInvalid
		}
		parent, prefix := rootID, ""
		for _, part := range parts {
			prefix = path.Join(prefix, part)
			if entryID, ok := folders[prefix]; ok {
				parent = entryID
				continue
			}
			entryID := id()
			if err := insertEntry(ctx, tx, projectID, entryID, parent, "folder", part, nil, nil); err != nil {
				return "", err
			}
			folders[prefix], parent = entryID, entryID
		}
		return parent, nil
	}
	for _, folder := range snapshot.Folders {
		if _, err := ensureFolder(folder); err != nil {
			return "", err
		}
	}
	var rootDocument string
	for _, file := range snapshot.Files {
		part := path.Base(file.Path)
		if !validEntryName(part) || path.Clean(file.Path) != file.Path || strings.HasPrefix(file.Path, "/") {
			return "", ErrInvalid
		}
		parentID, err := ensureFolder(path.Dir(file.Path))
		if err != nil {
			return "", err
		}
		entryID := id()
		switch file.Kind {
		case "doc":
			if err := insertEntry(ctx, tx, projectID, entryID, parentID, "doc", part, string(file.Content), nil); err != nil {
				return "", err
			}
			if file.Path == snapshot.RootDocumentPath {
				rootDocument = entryID
			}
		case "file":
			if err := s.copyTemplateAttachment(ctx, tx, projectID, entryID, parentID, part, file); err != nil {
				return "", err
			}
		default:
			return "", ErrInvalid
		}
	}
	if rootDocument == "" {
		return "", ErrInvalid
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects
		   SET name=$2, root_doc_id=$3, compiler=$4, image_name=$5,
		       spell_check_language=coalesce(nullif($6,''), spell_check_language), png2pdf=$7
		 WHERE id=$1`, projectID, name, rootDocument, snapshot.Compiler, snapshot.ImageName, language, snapshot.Png2PDF)
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return projectID, nil
}

func (s *Service) copyTemplateAttachment(ctx context.Context, tx *sql.Tx, projectID, entryID, parentID, filename string, file SnapshotFile) error {
	if file.Image != nil && file.Image.Builtin != "" {
		if _, _, err := builtinFile(file.Image.Builtin); err != nil {
			return err
		}
		return insertEntry(ctx, tx, projectID, entryID, parentID, "file", filename, nil, file.Image.Builtin)
	}
	data, err := s.ResolveImage(ctx, file)
	if err != nil {
		return err
	}
	_, contentType := classifyImport(filename, data)
	var objectID string
	raw := data
	if file.Image != nil {
		objectID = file.Image.ObjectID
		raw = nil
	}
	if err := insertEntry(ctx, tx, projectID, entryID, parentID, "file", filename, nil, uploadedAsset); err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_attachments (project_id,entry_id,git_hash,content_type,content,image_object_id,byte_size,content_sha256)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, projectID, entryID, GitBlobHash(data), contentType, raw, stringPointer(objectID), len(data), sha256Hex(data))
	return err
}

// StoreTemplatePreview saves one verified generated image in the private
// object store. The template routes control when its bytes are public.
func (s *Service) StoreTemplatePreview(ctx context.Context, key, filename string, data []byte) (string, error) {
	_ = key
	_ = filename
	if s.images == nil {
		return "", ErrImageStoreUnavailable
	}
	return s.images.SaveCAS(ctx, data)
}

func (s *Service) ReadTemplatePreview(ctx context.Context, objectID string) ([]byte, error) {
	if s.images == nil {
		return nil, ErrImageStoreUnavailable
	}
	return s.images.ReadPrivate(ctx, objectID)
}

func (s *Service) DiscardTemplatePreviews(objectIDs ...string) {
	s.discardStagedImages(objectIDs)
}

// RetireTemplatePreviews drains specific queued retirement entries immediately
// after template overwrite or deletion commits, leaving any failed removals in
// project_image_retirements for background retry.
func (s *Service) RetireTemplatePreviews(ctx context.Context, objectIDs ...string) {
	if s.images == nil || s.db == nil {
		return
	}
	retireCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	for _, id := range objectIDs {
		if id != "" {
			_, _ = s.retireQueuedImage(retireCtx, id)
		}
	}
}
