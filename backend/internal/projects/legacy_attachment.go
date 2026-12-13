package projects

import "context"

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
