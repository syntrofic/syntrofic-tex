package realtime

import (
	"context"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

// The uploader holds the project event lock across this broadcast so replicas
// see the external edit in the same order as ordinary socket edits.
func (s *Service) publishUploadedDocument(ctx context.Context, projectID string, replacement projects.UploadedDocument) {
	s.mu.Lock()
	var clients []*peer
	if room := s.rooms[projectID]; room != nil {
		for _, client := range room.peers {
			clients = append(clients, client)
		}
	}
	s.mu.Unlock()
	refs, err := s.documents.TrackedChanges(ctx, collaboration.Name(projectID, replacement.ID))
	tracked := collaboration.CommitResult{Version: replacement.Version, Tracked: refs, TrackedChanged: err == nil}
	source := replacement.Source
	if source == "" {
		source = "upload"
	}
	var operations []textops.Operation
	for _, client := range clients {
		if !s.activeSession(ctx, client) {
			continue
		}
		if _, err := s.projects.ReadDocument(ctx, client.user.ID, projectID, replacement.ID); err != nil {
			continue
		}
		author := client.visibleAuthor(replacement.AuthorID)
		if s.isWasmPeer(client, replacement.ID) {
			s.sendWasmUpdate(ctx, client, replacement.ID, replacement.Version, replacement.Update, author)
		} else {
			if operations == nil {
				operations = textops.Replacement(replacement.Before, replacement.After)
			}
			_ = sendEvent(ctx, client.socket, "otUpdateApplied", map[string]any{
				"v": replacement.Version - 1, "doc": replacement.ID, "op": operations,
				"meta": map[string]string{"source": source, "user_id": author, "type": "external"},
			})
		}
		s.sendTrackedChanges(ctx, client, replacement.ID, tracked)
	}
}
