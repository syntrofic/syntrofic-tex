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
)

const uploadedAsset = "project-attachment"

func NewWithImageStore(db *sql.DB, images *ImageStore) *Service {
	return &Service{db: db, images: images}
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

func (s *Service) insertImportedAttachment(ctx context.Context, tx *sql.Tx, projectID, entryID, parentID, filename, kind, contentType string, data []byte) (string, error) {
	var objectID string
	raw := data
	if kind == "image" {
		if s.images == nil {
			return "", ErrImageStoreUnavailable
		}
		var err error
		objectID, err = s.images.Save(ctx, entryID, filename, data)
		if err != nil {
			return objectID, err
		}
		loaded, err := s.images.ReadPrivate(ctx, objectID)
		if err != nil || !bytes.Equal(loaded, data) {
			return objectID, ErrImageStoreUnavailable
		}
		raw = nil
	}
	if err := insertEntry(ctx, tx, projectID, entryID, parentID, "file", filename, nil, uploadedAsset); err != nil {
		return objectID, err
	}
	_, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_attachments (project_id,entry_id,git_hash,content_type,content,image_object_id,byte_size,content_sha256)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8)`, projectID, entryID, GitBlobHash(data), contentType, raw, stringPointer(objectID), len(data), sha256Hex(data))
	return objectID, err
}

func (s *Service) discardStagedImages(ids []string) {
	if len(ids) == 0 || s.images == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	for _, objectID := range ids {
		if err := s.images.Remove(ctx, objectID); err != nil {
			slog.Warn("failed to remove an image after aborted project import")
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
