package realtime

import "context"

// PublishReviewEvent sends comment data only to unrestricted editors.
func (s *Service) PublishReviewEvent(ctx context.Context, project, event string, args ...any) {
	s.publishProjectEvent(ctx, project, event, false, args...)
}
