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
	case "new-chat-message", "edit-global-message", "delete-global-message":
		s.publishProjectEvent(ctx, project, event, false, args...)
	default:
		s.publishProjectEvent(ctx, project, event, true, args...)
	}
}

func (s *Service) publishProjectEvent(ctx context.Context, project, event string, allowRestricted bool, args ...any) {
	s.mu.Lock()
	room := s.rooms[project]
	var peers []*peer
	if room != nil {
		peers = make([]*peer, 0, len(room.peers))
		for _, client := range room.peers {
			peers = append(peers, client)
		}
	}
	s.mu.Unlock()

	for _, client := range peers {
		s.publishToPeer(ctx, client, event, allowRestricted, args...)
	}
}

func (s *Service) publishToPeer(ctx context.Context, client *peer, event string, allowRestricted bool, args ...any) {
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !s.identity.SessionActive(check, client.request, client.user.ID) {
		return
	}
	project, err := s.projects.OpenProject(check, client.user.ID, client.project)
	if err != nil || (project.RestrictedTokenMember && !allowRestricted) {
		return
	}
	_ = sendEvent(check, client.socket, event, args...)
}
