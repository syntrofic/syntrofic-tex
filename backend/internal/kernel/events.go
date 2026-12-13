package kernel

import "context"

// ProjectEventSink decouples domain mutation publishers from the realtime Socket.IO hub.
type ProjectEventSink interface {
	PublishProjectEvent(ctx context.Context, projectID, event string, args ...any)
	PublishReviewEvent(ctx context.Context, projectID, event string, args ...any)
	PublishMembership(ctx context.Context, projectID string)
}

// UserNotifier decouples notification producers from persistence/delivery.
type UserNotifier interface {
	Create(ctx context.Context, userID, key, templateKey string, messageOpts map[string]any) error
}
