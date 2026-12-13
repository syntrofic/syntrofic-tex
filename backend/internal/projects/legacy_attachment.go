package projects

import (
	"bytes"
	"context"
)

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
	kind, contentType := classifyImport(filename, data)
	digest := sha256Hex(data)
	if kind != "image" {
		return LegacyAttachment{Content: data, ContentType: contentType, ByteSize: len(data), ContentSHA256: digest}, nil
	}
	if len(data) > maxImageBytes {
		return LegacyAttachment{}, errImageRejected
	}
	if s.images == nil {
		return LegacyAttachment{}, ErrImageStoreUnavailable
	}
	if dryRun {
		return LegacyAttachment{ContentType: contentType, ByteSize: len(data), ContentSHA256: digest}, nil
	}
	object, err := s.images.Save(ctx, key, filename, data)
	result := LegacyAttachment{ContentType: contentType, ImageObject: object, ByteSize: len(data), ContentSHA256: digest}
	if err != nil {
		return result, err
	}
	loaded, err := s.images.ReadPrivate(ctx, object)
	if err != nil || !bytes.Equal(loaded, data) {
		return result, ErrImageStoreUnavailable
	}
	return result, nil
}

func (s *Service) DiscardLegacyAttachments(objects []string) {
	s.discardStagedImages(objects)
}
