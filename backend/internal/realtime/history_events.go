package realtime

import (
	"context"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

// PublishProjectEvent forwards committed changes to authorized editors.
func (s *Service) PublishProjectEvent(ctx context.Context, project, event string, args ...any) {
	switch event {
	case "documentReplaced":
		if len(args) == 1 {
			if document, ok := args[0].(projects.UploadedDocument); ok {
				s.publishUploadedDocument(ctx, project, document)
			}
		}
	case "new-chat-message", "edit-global-message", "delete-global-message", "new-comment-threads":
		s.publishProjectEvent(ctx, project, event, false, args...)
	default:
		s.publishProjectEvent(ctx, project, event, true, args...)
	}
}

func (s *Service) publishProjectEvent(ctx context.Context, project, event string, allowRestricted bool, args ...any) {
	s.deliverProjectEvent(ctx, project, event, allowRestricted, args...)
	s.publishCluster(ctx, "project_event", project, "", "", event, allowRestricted, args)
}

func (s *Service) deliverProjectEvent(ctx context.Context, project, event string, allowRestricted bool, args ...any) {
	peers := s.roomPeers(project)
	for _, client := range peers {
		s.publishToPeer(ctx, client, event, allowRestricted, args...)
	}
}

func (s *Service) publishToPeer(ctx context.Context, client *peer, event string, allowRestricted bool, args ...any) {
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !s.activeSession(check, client) {
		return
	}
	project, err := s.projects.OpenProject(check, client.user.ID, client.project)
	if err != nil || (project.RestrictedTokenMember && !allowRestricted) {
		return
	}
	_ = sendEvent(check, client.socket, event, args...)
}
