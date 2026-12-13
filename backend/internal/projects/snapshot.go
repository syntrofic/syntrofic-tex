package projects

import (
	"archive/zip"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

type SnapshotFile struct {
	ID      string
	Path    string
	Kind    string
	Version int64
	Content []byte
	Image   *SnapshotImage `json:"image,omitempty"`
}

type SnapshotImage struct {
	ObjectID string `json:"object_id,omitempty"`
	Builtin  string `json:"builtin,omitempty"`
	SHA256   string `json:"sha256"`
	Size     int    `json:"size"`
}

// Size returns the exact content size, including when only an immutable image
// reference is retained in a queued compile snapshot.
func (f SnapshotFile) Size() int {
	if f.Image != nil {
		return f.Image.Size
	}
	return len(f.Content)
}

type Snapshot struct {
	ProjectID          string
	Name               string
	Revision           int64
	RootDocumentPath   string
	SpellCheckLanguage string
	Folders            []string
	Compiler           string
	ImageName          string
	Png2PDF            bool
	Files              []SnapshotFile

	// Captured for compile submission, which persists its timeout separately.
	CompileTimeoutSeconds int `json:"-"`
}

// Snapshot reads an authorized project's complete set of files in one PostgreSQL snapshot.
// Paths are relative to the compile root. The revision and document versions identify the exact input read.
func (s *Service) Snapshot(ctx context.Context, userID, projectID string) (Snapshot, error) {
	return s.snapshot(ctx, userID, projectID, snapshotAll)
}

// SnapshotForCompile retains a verified image reference with a size and SHA-256.
// The worker resolves image bytes in memory immediately before writing them to
// its temporary build directory.
func (s *Service) SnapshotForCompile(ctx context.Context, userID, projectID string) (Snapshot, error) {
	return s.snapshot(ctx, userID, projectID, snapshotReferences)
}

// SnapshotForWordCount reads the confirmed source files without retrieving attachments.
func (s *Service) SnapshotForWordCount(ctx context.Context, userID, projectID string) (Snapshot, error) {
	return s.snapshot(ctx, userID, projectID, snapshotText)
}

type snapshotMode int

const (
	snapshotAll snapshotMode = iota
	snapshotReferences
	snapshotText
)

func (s *Service) snapshot(ctx context.Context, userID, projectID string, mode snapshotMode) (Snapshot, error) {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return Snapshot{}, err
	}
	defer tx.Rollback()
	p, err := readRecord(ctx, tx, userID, projectID)
	if err != nil {
		return Snapshot{}, err
	}
	entryMode := readEntriesFull
	switch mode {
	case snapshotText:
		entryMode = readEntriesText
	case snapshotReferences:
		entryMode = readEntriesCompile
	}
	rootID, children, err := readEntries(ctx, tx, projectID, entryMode)
	if err != nil {
		return Snapshot{}, err
	}
	out := Snapshot{
		ProjectID: p.id, Name: p.name, Revision: p.revision, Compiler: p.compiler, ImageName: p.imageName,
		Png2PDF: p.png2pdf, SpellCheckLanguage: p.spellCheckLanguage, Files: []SnapshotFile{},
	}
	if mode == snapshotReferences {
		features, err := accountfeatures.ForUser(ctx, tx, p.owner.ID, s.compile.CompileTimeoutSeconds())
		if err != nil {
			return Snapshot{}, err
		}
		out.CompileTimeoutSeconds = features.CompileTimeout
	}
	if mode != snapshotText {
		out.Folders = snapshotFolders(rootID, children)
	}
	type shaBackfill struct {
		entryID string
		size    int
		sha256  string
	}
	var backfills []shaBackfill
	for _, file := range walkEntries(rootID, children) {
		if mode == snapshotText && file.kind != "doc" {
			continue
		}
		if file.id == p.rootDocID {
			out.RootDocumentPath = file.path
		}
		item := SnapshotFile{ID: file.id, Path: file.path, Kind: file.kind, Version: file.version}
		if file.kind == "doc" {
			item.Content = []byte(file.body)
			out.Files = append(out.Files, item)
			continue
		}
		if file.kind == "file" {
			bundledImage := file.asset != uploadedAsset
			if mode == snapshotReferences && bundledImage {
				meta, err := frogImageMeta(file.asset)
				if err != nil {
					return Snapshot{}, err
				}
				item.Image = &meta
				out.Files = append(out.Files, item)
				continue
			}
			if mode == snapshotReferences && file.imageObjectID != "" {
				if file.hash != "" && file.byteSize.Valid && file.byteSize.Int64 >= 0 && file.byteSize.Int64 <= maxImageBytes && len(file.contentSHA256) == 64 {
					item.Image = &SnapshotImage{
						ObjectID: file.imageObjectID,
						SHA256:   file.contentSHA256,
						Size:     int(file.byteSize.Int64),
					}
					out.Files = append(out.Files, item)
					continue
				}
				content, err := s.attachmentBytes(ctx, file.entry)
				if err != nil {
					return Snapshot{}, err
				}
				digest := sha256Hex(content)
				item.Image = &SnapshotImage{
					ObjectID: file.imageObjectID,
					SHA256:   digest,
					Size:     len(content),
				}
				backfills = append(backfills, shaBackfill{entryID: file.id, size: len(content), sha256: digest})
				out.Files = append(out.Files, item)
				continue
			}
			content, err := s.attachmentBytes(ctx, file.entry)
			if err != nil {
				return Snapshot{}, err
			}
			item.Content = content
		}
		out.Files = append(out.Files, item)
	}
	if err := tx.Commit(); err != nil {
		return Snapshot{}, err
	}
	for _, b := range backfills {
		_, _ = s.db.ExecContext(ctx, `
			UPDATE syntrofic_tex.project_attachments
			   SET byte_size = coalesce(byte_size, $3), content_sha256 = $4
			 WHERE project_id = $1 AND entry_id = $2 AND content_sha256 IS NULL`,
			projectID, b.entryID, b.size, b.sha256)
	}
	return out, nil
}

var frogBuiltinMeta = sync.OnceValues(func() (SnapshotImage, error) {
	data, _, err := builtinFile("example-project-sp/frog.jpg")
	if err != nil {
		return SnapshotImage{}, err
	}
	return SnapshotImage{
		Builtin: "example-project-sp/frog.jpg",
		SHA256:  sha256Hex(data),
		Size:    len(data),
	}, nil
})

func frogImageMeta(asset string) (SnapshotImage, error) {
	if asset != "example-project-sp/frog.jpg" {
		return SnapshotImage{}, errors.New("unknown bundled project asset")
	}
	return frogBuiltinMeta()
}

func builtinFile(asset string) ([]byte, string, error) {
	if asset != "example-project-sp/frog.jpg" {
		return nil, "", errors.New("unknown bundled project asset")
	}
	data, err := templates.ReadFile("templates/" + asset)
	return data, "5b889ef3cf71c83a4c027c4e4dc3d1a106b27809", err
}

const (
	maxBatchZIPProjects          = 50
	maxBatchZIPUncompressedBytes = 1 << 30
)

func (s *Service) downloadProjectsZIP(w http.ResponseWriter, r *http.Request, userID string) error {
	rawIDs := strings.Split(r.URL.Query().Get("project_ids"), ",")
	seen := make(map[string]bool, len(rawIDs))
	ids := make([]string, 0, len(rawIDs))
	for _, projectID := range rawIDs {
		if !kernel.ValidObjectID(projectID) {
			return ErrInvalid
		}
		if !seen[projectID] {
			seen[projectID] = true
			ids = append(ids, projectID)
		}
	}
	if len(ids) == 0 || len(ids) > maxBatchZIPProjects {
		return ErrLimit
	}

	// Resolve the entire batch before preparing any files. A single missing or
	// inaccessible project must not disclose an authorized subset.
	ctx := r.Context()
	if err := s.authorizeDownloadBatch(ctx, userID, ids); err != nil {
		return err
	}
	archive, err := os.CreateTemp("", "syntrofic-projects-*.zip")
	if err != nil {
		return err
	}
	defer os.Remove(archive.Name())
	defer archive.Close()
	writer := zip.NewWriter(archive)
	names := map[string]bool{}
	var cumulativeBytes int64
	for _, projectID := range ids {
		snapshot, err := s.Snapshot(ctx, userID, projectID)
		if err != nil {
			return err
		}
		for _, file := range snapshot.Files {
			cumulativeBytes += int64(file.Size())
			if cumulativeBytes > maxBatchZIPUncompressedBytes {
				return ErrLimit
			}
		}
		entry, err := writer.CreateHeader(&zip.FileHeader{
			Name: batchZIPFilename(snapshot.Name, names), Method: zip.Store,
		})
		if err != nil {
			return err
		}
		if err := s.writeProjectZIP(ctx, entry, snapshot); err != nil {
			return err
		}
	}
	if err := writer.Close(); err != nil {
		return err
	}
	filename := fmt.Sprintf("Overleaf Projects (%d items).zip", len(ids))
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": filename}))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Accel-Buffering", "no")
	http.ServeContent(w, r, filename, time.Time{}, archive)
	return nil
}

func (s *Service) authorizeDownloadBatch(ctx context.Context, userID string, ids []string) error {
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := readRecord(ctx, tx, userID, id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func (s *Service) writeProjectZIP(ctx context.Context, destination io.Writer, snapshot Snapshot) error {
	// The project download records file paths. Empty folders have no archive
	// entries, the same as in the upstream single-project download.
	snapshot.Folders = nil
	return s.WriteSnapshotZIP(ctx, destination, snapshot)
}

func batchZIPFilename(project string, seen map[string]bool) string {
	base := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return '_'
		}
		return r
	}, project))
	if base == "" || base == "." || base == ".." {
		base = "Project"
	}
	name := base + ".zip"
	for suffix := 2; seen[strings.ToLower(name)]; suffix++ {
		name = fmt.Sprintf("%s (%d).zip", base, suffix)
	}
	seen[strings.ToLower(name)] = true
	return name
}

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
	var patch treePatch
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
			patch.entries = append(patch.entries, treeEntryRow{
				id:       entryID,
				parentID: parent,
				kind:     "folder",
				name:     part,
			})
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
			patch.entries = append(patch.entries, treeEntryRow{
				id:       entryID,
				parentID: parentID,
				kind:     "doc",
				name:     part,
				hasBody:  true,
				body:     string(file.Content),
			})
			if file.Path == snapshot.RootDocumentPath {
				rootDocument = entryID
			}
		case "file":
			if err := s.stageTemplateAttachment(ctx, &patch, entryID, parentID, part, file); err != nil {
				return "", err
			}
		default:
			return "", ErrInvalid
		}
	}
	if rootDocument == "" {
		return "", ErrInvalid
	}
	if _, err := applyTreePatchTx(ctx, tx, projectID, patch); err != nil {
		return "", err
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

func (s *Service) stageTemplateAttachment(ctx context.Context, patch *treePatch, entryID, parentID, filename string, file SnapshotFile) error {
	if file.Image != nil && file.Image.Builtin != "" {
		if _, _, err := builtinFile(file.Image.Builtin); err != nil {
			return err
		}
		patch.entries = append(patch.entries, treeEntryRow{
			id:       entryID,
			parentID: parentID,
			kind:     "file",
			name:     filename,
			hasAsset: true,
			asset:    file.Image.Builtin,
		})
		return nil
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
	patch.entries = append(patch.entries, treeEntryRow{
		id:       entryID,
		parentID: parentID,
		kind:     "file",
		name:     filename,
		hasAsset: true,
		asset:    uploadedAsset,
	})
	patch.attachments = append(patch.attachments, treeAttachmentRow{
		entryID:     entryID,
		gitHash:     GitBlobHash(data),
		contentType: contentType,
		hasContent:  raw != nil,
		content:     raw,
		hasObjectID: objectID != "",
		objectID:    objectID,
		byteSize:    int64(len(data)),
		sha256:      sha256Hex(data),
	})
	return nil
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
