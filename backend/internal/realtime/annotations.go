package realtime

import (
	"context"

	"github.com/syntrofic/syntrofic-tex/backend/internal/annotations"
)

// SetReview attaches committed comment ranges to document joins.
// Call before registering the realtime handlers.
func (s *Service) SetReview(review *annotations.Service) {
	s.review = review
}

// PublishReviewEvent sends comment data only to unrestricted editors.
func (s *Service) PublishReviewEvent(ctx context.Context, project, event string, args ...any) {
	s.publishProjectEvent(ctx, project, event, false, args...)
}
