package projects

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"regexp"
)

const maxImageBytes = 50 << 20

var (
	ErrImageStoreUnavailable = errors.New("private image storage is unavailable")
	errImageRejected         = errors.New("private image store cannot accept this image format or size")
	imageObjectID            = regexp.MustCompile(`^[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
)

// ImageStore persists original project image bytes. Compile snapshots keep an
// immutable object id plus size and SHA-256; the bytes must be returned exactly.
// The store talks to s3lite (or a local fixture). It does not send images through
// the image-service conversion API, which would change the payload.
type ImageStore struct {
	backend imageBackend
}

type imageBackend interface {
	put(ctx context.Context, id string, data []byte) error
	get(ctx context.Context, id string) ([]byte, error)
	delete(ctx context.Context, id string) error
}

func newImageStore(backend imageBackend) *ImageStore {
	return &ImageStore{backend: backend}
}

func (s *ImageStore) save(ctx context.Context, key, filename string, data []byte) (string, error) {
	_ = filename
	if s == nil || s.backend == nil {
		return "", ErrImageStoreUnavailable
	}
	if len(data) > maxImageBytes {
		return "", errImageRejected
	}
	objectID := key
	if fixed, ok := s.backend.(interface{ fixedSaveID() string }); ok {
		if id := fixed.fixedSaveID(); id != "" {
			objectID = id
		}
	}
	if !imageObjectID.MatchString(objectID) {
		objectID = newImageObjectID()
	}
	if err := s.backend.put(ctx, objectID, data); err != nil {
		return "", err
	}
	return objectID, nil
}

// ReadPrivate returns original image bytes for a stored object id.
func (s *ImageStore) ReadPrivate(ctx context.Context, objectID string) ([]byte, error) {
	if s == nil || s.backend == nil || !imageObjectID.MatchString(objectID) {
		return nil, ErrImageStoreUnavailable
	}
	data, err := s.backend.get(ctx, objectID)
	if err != nil || len(data) > maxImageBytes {
		return nil, ErrImageStoreUnavailable
	}
	return data, nil
}

func (s *ImageStore) remove(ctx context.Context, objectID string) error {
	if s == nil || s.backend == nil {
		return ErrImageStoreUnavailable
	}
	if !imageObjectID.MatchString(objectID) {
		return ErrImageStoreUnavailable
	}
	return s.backend.delete(ctx, objectID)
}

func newImageObjectID() string {
	var value [16]byte
	_, _ = rand.Read(value[:])
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", value[0:4], value[4:6], value[6:8], value[8:10], value[10:])
}
