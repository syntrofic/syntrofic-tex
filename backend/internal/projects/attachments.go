package projects

import (
	"bytes"
	"context"
	"crypto/sha1"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/blobstore"
)

const uploadedAsset = "project-attachment"

func NewWithImageStore(db *sql.DB, images *ImageStore) *Service {
	return &Service{db: db, images: images}
}

// BlobStore returns the unified content-addressed blob store if configured.
func (s *Service) BlobStore() *ImageStore {
	return s.images
}

func UpsertBlobTx(ctx context.Context, tx *sql.Tx, digest string, size int64) error {
	if !blobstore.IsSHA256Key(digest) {
		return nil
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.blobs (sha256, byte_size, touched_at)
		VALUES ($1, $2, CURRENT_TIMESTAMP)
		ON CONFLICT (sha256) DO UPDATE SET touched_at = CURRENT_TIMESTAMP`,
		digest, size)
	return err
}

func isBlobReferenced(ctx context.Context, query interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}, objectID string) (bool, error) {
	var inUse bool
	err := query.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM syntrofic_tex.project_attachments WHERE image_object_id=$1
		UNION ALL SELECT 1 FROM syntrofic_tex.history_entries WHERE image_object_id=$1
		UNION ALL SELECT 1 FROM syntrofic_tex.template_image_refs WHERE image_object_id=$1
		UNION ALL SELECT 1 FROM syntrofic_tex.templates WHERE preview_object_id=$1 OR thumbnail_object_id=$1
		UNION ALL SELECT 1 FROM syntrofic_tex.compile_artifacts WHERE sha256=$1
		UNION ALL SELECT 1 FROM syntrofic_tex.compile_auxiliaries WHERE blob_sha256=$1
		UNION ALL SELECT 1 FROM syntrofic_tex.compile_builds WHERE input_sha256=$1
	)`, objectID).Scan(&inUse)
	return inUse, err
}

func sha256Hex(data []byte) string {
	digest := sha256.Sum256(data)
	return hex.EncodeToString(digest[:])
}

func GitBlobHash(data []byte) string {
	// The upstream file tree exposes Git's blob identity. Authorization and
	// transport security do not rely on this compatibility hash.
	digest := sha1.New()
	_, _ = fmt.Fprintf(digest, "blob %d\x00", len(data))
	_, _ = digest.Write(data)
	return hex.EncodeToString(digest.Sum(nil))
}

func looksLikeSVG(data []byte) bool {
	data = data[:min(len(data), 64<<10)]
	if !bytes.Contains(data, []byte("<")) {
		return false
	}
	decoder := xml.NewDecoder(bytes.NewReader(data))
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if start, ok := token.(xml.StartElement); ok {
			return strings.EqualFold(start.Name.Local, "svg")
		}
	}
}

func (s *Service) prepareAttachment(ctx context.Context, entryID, parentID, filename, kind, contentType string, data []byte) (treeEntryRow, treeAttachmentRow, string, error) {
	if len(data) > maxImageBytes {
		return treeEntryRow{}, treeAttachmentRow{}, "", errImageRejected
	}
	var objectID string
	raw := data
	digest := sha256Hex(data)
	if s.images != nil {
		var err error
		objectID, err = s.images.SaveCAS(ctx, data)
		if err != nil {
			return treeEntryRow{}, treeAttachmentRow{}, objectID, err
		}
		raw = nil
	} else if kind == "image" {
		return treeEntryRow{}, treeAttachmentRow{}, "", ErrImageStoreUnavailable
	}
	entry := treeEntryRow{
		id:       entryID,
		parentID: parentID,
		kind:     "file",
		name:     filename,
		hasAsset: true,
		asset:    uploadedAsset,
	}
	attachment := treeAttachmentRow{
		entryID:     entryID,
		gitHash:     GitBlobHash(data),
		contentType: contentType,
		hasContent:  raw != nil,
		content:     raw,
		hasObjectID: objectID != "",
		objectID:    objectID,
		byteSize:    int64(len(data)),
		sha256:      digest,
	}
	return entry, attachment, objectID, nil
}

func (s *Service) insertImportedAttachment(ctx context.Context, tx *sql.Tx, projectID, entryID, parentID, filename, kind, contentType string, data []byte) (string, error) {
	entry, attachment, objectID, err := s.prepareAttachment(ctx, entryID, parentID, filename, kind, contentType, data)
	if err != nil {
		return objectID, err
	}
	patch := treePatch{
		entries:     []treeEntryRow{entry},
		attachments: []treeAttachmentRow{attachment},
	}
	if objectID != "" {
		patch.blobs = []treeBlobRow{{digest: objectID, size: attachment.byteSize}}
	}
	_, err = applyTreePatchTx(ctx, tx, projectID, patch)
	return objectID, err
}

func (s *Service) discardStagedImages(ids []string) {
	if len(ids) == 0 || s.images == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	seen := make(map[string]struct{}, len(ids))
	for _, objectID := range ids {
		if objectID == "" {
			continue
		}
		if _, dup := seen[objectID]; dup {
			continue
		}
		seen[objectID] = struct{}{}
		if s.db != nil {
			if inUse, err := isBlobReferenced(ctx, s.db, objectID); err != nil || inUse {
				continue
			}
		}
		if err := s.images.Remove(ctx, objectID); err != nil {
			slog.Warn("failed to remove a staged blob after aborted project import")
		}
	}
}

func (s *Service) attachmentBytes(ctx context.Context, item entry) ([]byte, error) {
	if item.asset != uploadedAsset {
		data, _, err := builtinFile(item.asset)
		return data, err
	}
	if item.hash == "" {
		return nil, errors.New("missing project attachment record")
	}
	if item.imageObjectID == "" {
		return item.data, nil
	}
	if s.images == nil {
		return nil, ErrImageStoreUnavailable
	}
	data, err := s.images.ReadPrivate(ctx, item.imageObjectID)
	if err != nil || GitBlobHash(data) != item.hash {
		return nil, ErrImageStoreUnavailable
	}
	return data, nil
}

// ResolveImage resolves an immutable queued reference and verifies its original
// size and SHA-256. Ordinary files already carry their bytes.
func (s *Service) ResolveImage(ctx context.Context, file SnapshotFile) ([]byte, error) {
	image := file.Image
	if image == nil {
		return file.Content, nil
	}
	if image.Size < 0 || image.Size > maxImageBytes || len(image.SHA256) != sha256.Size*2 ||
		(image.ObjectID == "") == (image.Builtin == "") {
		return nil, ErrImageStoreUnavailable
	}
	var data []byte
	var err error
	if image.Builtin != "" {
		data, _, err = builtinFile(image.Builtin)
	} else if s.images != nil {
		data, err = s.images.ReadPrivate(ctx, image.ObjectID)
	} else {
		return nil, ErrImageStoreUnavailable
	}
	if err != nil || len(data) != image.Size {
		return nil, ErrImageStoreUnavailable
	}
	digest := sha256.Sum256(data)
	if image.SHA256 != hex.EncodeToString(digest[:]) {
		return nil, ErrImageStoreUnavailable
	}
	return data, nil
}

const maxImageBytes = blobstore.MaxImageBytes

// Type and constructor aliases preserving the public projects API backed by
// the unified internal/blobstore package.
type (
	ImageStore   = blobstore.Store
	S3Config     = blobstore.S3Config
	MemoryImages = blobstore.Memory
)

var (
	ErrImageStoreUnavailable = blobstore.ErrUnavailable
	errImageRejected         = blobstore.ErrRejected

	ImageStoreFromEnv      = blobstore.FromEnv
	NewS3ImageStore        = blobstore.NewS3
	NewMemoryImageStore    = blobstore.NewMemory
	NewDirectoryImageStore = blobstore.NewDirectory
)

// ResolveHistoricalAttachment resolves an immutable attachment read by the
// history package after project authorization.
func (s *Service) ResolveHistoricalAttachment(ctx context.Context, asset, gitHash, objectID string, content []byte) ([]byte, error) {
	return s.attachmentBytes(ctx, entry{asset: asset, hash: gitHash, imageObjectID: objectID, data: content})
}

// LegacyAttachment describes a file that was noneditable in the upstream tree.
// The source's entity type takes precedence over extension-based classification.
type LegacyAttachment struct {
	Content       []byte
	ContentType   string
	ImageObject   string
	ByteSize      int
	ContentSHA256 string
}

func (s *Service) PrepareLegacyAttachment(ctx context.Context, key, filename string, data []byte, dryRun bool) (LegacyAttachment, error) {
	_ = key
	kind, contentType := classifyImport(filename, data)
	digest := sha256Hex(data)
	if len(data) > maxImageBytes {
		return LegacyAttachment{}, errImageRejected
	}
	if s.images == nil {
		if kind == "image" {
			return LegacyAttachment{}, ErrImageStoreUnavailable
		}
		return LegacyAttachment{Content: data, ContentType: contentType, ByteSize: len(data), ContentSHA256: digest}, nil
	}
	if dryRun {
		return LegacyAttachment{ContentType: contentType, ByteSize: len(data), ContentSHA256: digest}, nil
	}
	object, err := s.images.SaveCAS(ctx, data)
	return LegacyAttachment{ContentType: contentType, ImageObject: object, ByteSize: len(data), ContentSHA256: digest}, err
}

func (s *Service) DiscardLegacyAttachments(objects []string) {
	s.discardStagedImages(objects)
}
