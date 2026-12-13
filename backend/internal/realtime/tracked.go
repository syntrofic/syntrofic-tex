package realtime

import (
	"context"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func (s *Service) projectReviewPayload(ctx context.Context, project projects.ProjectView) (any, error) {
	if s.review == nil || project.RestrictedTokenMember {
		return project, nil
	}
	project.Features.TrackChangesVisible = true
	project.Features.TrackChanges = project.Features.TrackChanges && s.review.HasTrackedChanges()
	if !project.Features.TrackChanges {
		return project, nil
	}
	settings, err := s.review.TrackSettings(ctx, project.ID)
	return struct {
		projects.ProjectView
		Settings map[string]bool `json:"trackChangesState"`
	}{project, settings}, err
}

// PublishTrackedChanges runs under the project event lock after a reviewer
// accepts marks or an editor rejects them through the review panel.
func (s *Service) PublishTrackedChanges(ctx context.Context, project, document, author string, result collaboration.CommitResult) {
	s.deliverTrackedChanges(ctx, project, document, author, result)
	s.publishCluster(ctx, "tracked", project, "", author, "", false, clusterTrackedPayload{
		Document:       document,
		Changed:        result.Changed,
		Before:         result.Before,
		After:          result.After,
		Version:        result.Version,
		Tracked:        result.Tracked,
		TrackedChanged: result.TrackedChanged,
	})
}

func (s *Service) deliverTrackedChanges(ctx context.Context, project, document, author string, result collaboration.CommitResult) {
	clients := s.roomPeers(project)
	if len(clients) == 0 {
		return
	}
	var legacy []textops.Operation
	for _, client := range clients {
		if !s.activeSession(ctx, client) {
			continue
		}
		if _, err := s.projects.ReadDocument(ctx, client.user.ID, project, document); err != nil {
			continue
		}
		actor := client.visibleAuthor(author)
		if result.Changed {
			if s.isWasmPeer(client, document) {
				s.sendWasmUpdate(ctx, client, document, result.Version, result.Update, actor)
			} else {
				if legacy == nil {
					legacy = textops.Replacement(result.Before, result.After)
				}
				_ = sendEvent(ctx, client.socket, "otUpdateApplied", map[string]any{
					"v": result.Version - 1, "doc": document, "op": legacy,
					"meta": map[string]string{"source": "review", "user_id": actor},
				})
			}
		}
		s.sendTrackedChanges(ctx, client, document, result)
	}
}

func (s *Service) sendTrackedChanges(ctx context.Context, target *peer, document string, result collaboration.CommitResult) {
	if target.restricted || !result.TrackedChanged {
		return
	}
	_ = sendEvent(ctx, target.socket, "tracked-changes-state", document, result.Version, result.Tracked)
}
