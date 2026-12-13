// Package blobstore persists content-addressed binary blobs and legacy UUID
// image objects across S3/s3lite, local directory, and in-memory backends.
package blobstore

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"regexp"
)

const (
	// MaxImageBytes caps the size of a stored legacy private image object.
	MaxImageBytes = 50 << 20
	// MaxBlobBytes caps the size of any content-addressed blob object.
	MaxBlobBytes = 64 << 20
)

var (
	ErrUnavailable = errors.New("private image storage is unavailable")
	ErrRejected    = errors.New("private image store cannot accept this image format or size")

	objectIDFormat = regexp.MustCompile(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	sha256Format   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// IsUUIDKey reports whether id matches a legacy UUID v4 object identifier.
func IsUUIDKey(id string) bool { return objectIDFormat.MatchString(id) }

// IsSHA256Key reports whether id is a 64-character lowercase hex SHA-256 CAS key.
func IsSHA256Key(id string) bool { return sha256Format.MatchString(id) }

// ValidObjectID reports whether id is either a legacy UUID object id or a CAS SHA-256 key.
func ValidObjectID(id string) bool { return IsUUIDKey(id) || IsSHA256Key(id) }

// Store persists binary project attachments, compile outputs, and template previews.
type Store struct {
	backend blobBackend
}

type blobBackend interface {
	put(ctx context.Context, id string, data []byte) error
	putCAS(ctx context.Context, id string, data []byte) error
	get(ctx context.Context, id string, maxBytes int) ([]byte, error)
	openReadSeeker(ctx context.Context, id string, maxBytes int) (io.ReadSeekCloser, int64, bool, error)
	delete(ctx context.Context, id string) error
}

func newStore(backend blobBackend) *Store {
	return &Store{backend: backend}
}

// Save stores original bytes under a UUID key (legacy callers) and returns the assigned object id.
func (s *Store) Save(ctx context.Context, key, filename string, data []byte) (string, error) {
	_ = filename
	if s == nil || s.backend == nil {
		return "", ErrUnavailable
	}
	if len(data) > MaxImageBytes {
		return "", ErrRejected
	}
	objectID := key
	if fixed, ok := s.backend.(interface{ fixedSaveID() string }); ok {
		if id := fixed.fixedSaveID(); id != "" {
			objectID = id
		}
	}
	if !objectIDFormat.MatchString(objectID) {
		objectID = newObjectID()
	}
	if err := s.backend.put(ctx, objectID, data); err != nil {
		return "", err
	}
	return objectID, nil
}

// SaveCAS deduplicates and stores data under its 64-character lowercase hex SHA-256 digest.
func (s *Store) SaveCAS(ctx context.Context, data []byte) (string, error) {
	if s == nil || s.backend == nil {
		return "", ErrUnavailable
	}
	if len(data) > MaxBlobBytes {
		return "", ErrRejected
	}
	sum := sha256.Sum256(data)
	id := hex.EncodeToString(sum[:])
	if err := s.backend.putCAS(ctx, id, data); err != nil {
		return "", err
	}
	return id, nil
}

// ReadPrivate returns original bytes for either a UUID image id or a CAS SHA-256 key.
func (s *Store) ReadPrivate(ctx context.Context, objectID string) ([]byte, error) {
	return s.readBounded(ctx, objectID, MaxImageBytes, MaxBlobBytes)
}

// ReadCAS returns stored bytes for a CAS SHA-256 key or legacy UUID key up to MaxBlobBytes.
func (s *Store) ReadCAS(ctx context.Context, id string) ([]byte, error) {
	return s.readBounded(ctx, id, MaxBlobBytes, MaxBlobBytes)
}

func (s *Store) readBounded(ctx context.Context, id string, uuidMax, casMax int) ([]byte, error) {
	if s == nil || s.backend == nil {
		return nil, ErrUnavailable
	}
	var limit int
	switch {
	case IsUUIDKey(id):
		limit = uuidMax
	case IsSHA256Key(id):
		limit = casMax
	default:
		return nil, ErrUnavailable
	}
	data, err := s.backend.get(ctx, id, limit)
	if err != nil || len(data) > limit {
		return nil, ErrUnavailable
	}
	return data, nil
}

// OpenReadSeeker opens a local seekable file handle (enabling sendfile(2) zero-copy HTTP serving).
// For non-local backends (S3, memory), ok is false and callers fall back to ReadCAS.
func (s *Store) OpenReadSeeker(ctx context.Context, id string) (io.ReadSeekCloser, int64, bool, error) {
	if s == nil || s.backend == nil || !ValidObjectID(id) {
		return nil, 0, false, ErrUnavailable
	}
	return s.backend.openReadSeeker(ctx, id, MaxBlobBytes)
}

// Remove deletes a stored object id (UUID or CAS SHA-256) from the backend.
func (s *Store) Remove(ctx context.Context, objectID string) error {
	if s == nil || s.backend == nil || !ValidObjectID(objectID) {
		return ErrUnavailable
	}
	return s.backend.delete(ctx, objectID)
}

func newObjectID() string {
	var value [16]byte
	_, _ = rand.Read(value[:])
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", value[0:4], value[4:6], value[6:8], value[8:10], value[10:])
}
