package realtime

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/coder/websocket"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

// PublishMembership refreshes the upstream modal after a committed change.
// The event contains only invalidation flags. Clients reload data through
// their normal permission-checked HTTP routes.
func (s *Service) PublishMembership(projectID string, change projects.MembershipChange) {
	s.deliverMembership(projectID, change)
	if s.clusterEnabled() {
		go func() {
			ctx, cancel := context.WithTimeout(s.baseContext(), 5*time.Second)
			defer cancel()
			s.publishCluster(ctx, "membership", projectID, "", "", "", false, toClusterMembershipPayload(change))
		}()
	}
}

func (s *Service) deliverMembership(projectID string, change projects.MembershipChange) {
	connected := s.roomPeers(projectID)
	if len(connected) == 0 {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(s.baseContext(), 5*time.Second)
		defer cancel()
		for _, client := range connected {
			if change.Deleted {
				_ = sendEvent(ctx, client.socket, "project:access:revoked")
				_ = client.socket.Close(websocket.StatusPolicyViolation, "project access ended")
				continue
			}
			if !s.activeSession(ctx, client) {
				if client.guest && change.GuestsChanged {
					_ = sendEvent(ctx, client.socket, "project:access:revoked")
					_ = client.socket.Close(websocket.StatusPolicyViolation, "project access ended")
				}
				continue
			}
			_, err := s.projects.OpenProject(ctx, client.user.ID, projectID)
			if (client.user.ID == change.RevokedUser || change.PublicAccess == "private") && errors.Is(err, projects.ErrForbidden) {
				_ = sendEvent(ctx, client.socket, "project:access:revoked")
				_ = client.socket.Close(websocket.StatusPolicyViolation, "project access ended")
				continue
			}
			if err != nil {
				continue
			}
			if slices.Contains(change.ReconnectUsers, client.user.ID) {
				_ = sendEvent(ctx, client.socket, "reconnectGracefully")
				target := client
				time.AfterFunc(3*time.Second, func() {
					_ = target.socket.Close(websocket.StatusNormalClosure, "permissions updated")
				})
				continue
			}
			if change.PublicAccess != "" {
				_ = sendEvent(ctx, client.socket, "project:publicAccessLevel:changed", map[string]string{"newAccessLevel": change.PublicAccess})
			}
			if !client.restricted && (change.Members || change.Invites || change.AccessRequests) {
				_ = sendEvent(ctx, client.socket, "project:membership:changed", change)
			}
		}
	}()
}
