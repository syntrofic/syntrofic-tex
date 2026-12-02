package projects

import (
	"bytes"
	"context"
)

// LegacyAttachment describes a file that was noneditable in the upstream tree.
// The source's entity type takes precedence over extension-based classification.
type LegacyAttachment struct {
	Content     []byte
	ContentType string
	ImageObject string
}

func (s *Service) PrepareLegacyAttachment(ctx context.Context, key, filename string, data []byte, dryRun bool) (LegacyAttachment, error) {
	kind, contentType := classifyImport(filename, data)
	if kind != "image" {
		return LegacyAttachment{Content: data, ContentType: contentType}, nil
	}
	if len(data) > maxImageBytes {
		return LegacyAttachment{}, errImageRejected
	}
	if s.images == nil {
		return LegacyAttachment{}, ErrImageStoreUnavailable
	}
	if dryRun {
		return LegacyAttachment{ContentType: contentType}, nil
	}
	object, err := s.images.save(ctx, key, filename, data)
	result := LegacyAttachment{ContentType: contentType, ImageObject: object}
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
