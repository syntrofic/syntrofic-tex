package projects

import "context"

// ResolveHistoricalAttachment resolves an immutable attachment read by the
// history package after project authorization.
func (s *Service) ResolveHistoricalAttachment(ctx context.Context, asset, gitHash, objectID string, content []byte) ([]byte, error) {
	return s.attachmentBytes(ctx, entry{asset: asset, hash: gitHash, imageObjectID: objectID, data: content})
}
