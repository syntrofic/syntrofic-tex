package realtime

import (
	"context"
	"time"
)

// PublishProjectEvent forwards a committed tree change to authorized editors.
func (s *Service) PublishProjectEvent(ctx context.Context, project, event string, args ...any) {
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
		s.publishToPeer(ctx, client, event, args...)
	}
}

func (s *Service) publishToPeer(ctx context.Context, client *peer, event string, args ...any) {
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if !s.identity.SessionActive(check, client.request, client.user.ID) {
		return
	}
	if _, err := s.projects.OpenProject(check, client.user.ID, client.project); err != nil {
		return
	}
	_ = sendEvent(check, client.socket, event, args...)
}
