// Package imagestore persists immutable original project image bytes across
// S3/s3lite, directory, and in-memory backends.
package imagestore

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
)

// MaxImageBytes caps the size of a stored private image object.
const MaxImageBytes = 50 << 20

var (
	ErrUnavailable = errors.New("private image storage is unavailable")
	ErrRejected    = errors.New("private image store cannot accept this image format or size")
	objectIDFormat = regexp.MustCompile(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// Store persists original project image bytes. Compile snapshots keep an
// immutable object id plus size and SHA-256; the bytes must be returned exactly.
// The store talks to s3lite (or a local fixture). It does not send images through
// the image-service conversion API, which would change the payload.
type Store struct {
	backend imageBackend
}

type imageBackend interface {
	put(ctx context.Context, id string, data []byte) error
	get(ctx context.Context, id string) ([]byte, error)
	delete(ctx context.Context, id string) error
}

func newStore(backend imageBackend) *Store {
	return &Store{backend: backend}
}

// Save stores original bytes and returns the assigned object id.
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

// ReadPrivate returns original image bytes for a stored object id.
func (s *Store) ReadPrivate(ctx context.Context, objectID string) ([]byte, error) {
	if s == nil || s.backend == nil || !objectIDFormat.MatchString(objectID) {
		return nil, ErrUnavailable
	}
	data, err := s.backend.get(ctx, objectID)
	if err != nil || len(data) > MaxImageBytes {
		return nil, ErrUnavailable
	}
	return data, nil
}

// Remove deletes a stored object id from the private image backend.
func (s *Store) Remove(ctx context.Context, objectID string) error {
	if s == nil || s.backend == nil {
		return ErrUnavailable
	}
	if !objectIDFormat.MatchString(objectID) {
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
