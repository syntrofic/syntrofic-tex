package realtime

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	"github.com/coder/websocket"
	"github.com/jackc/pgx/v5"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/tracked"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const (
	realtimeChannel          = "syntrofic_tex_realtime"
	maxClusterNotifyBytes    = 7500
	clusterKeepaliveInterval = 25 * time.Second
)

type clusterEnvelope struct {
	Seq             int64           `json:"seq,omitempty"`
	Origin          string          `json:"origin"`
	Kind            string          `json:"kind"`
	Project         string          `json:"project"`
	ClientID        string          `json:"clientId,omitempty"`
	AuthorID        string          `json:"authorId,omitempty"`
	AllowRestricted bool            `json:"allowRestricted,omitempty"`
	Event           string          `json:"event,omitempty"`
	Payload         json.RawMessage `json:"payload,omitempty"`
}

type clusterOTPayload struct {
	Document       string              `json:"doc"`
	Version        int64               `json:"v"`
	Operations     []textops.Operation `json:"op"`
	ResultVersion  int64               `json:"rv"`
	UpdateB64      string              `json:"update,omitempty"`
	Tracked        []tracked.Ref       `json:"tracked,omitempty"`
	TrackedChanged bool                `json:"trackedChanged,omitempty"`
}

type clusterWasmPayload struct {
	Document       string              `json:"doc"`
	Changed        *bool               `json:"changed,omitempty"`
	UpdateB64      string              `json:"update"`
	Operations     []textops.Operation `json:"op,omitempty"`
	Before         string              `json:"before,omitempty"`
	After          string              `json:"after,omitempty"`
	Version        int64               `json:"v"`
	Tracked        []tracked.Ref       `json:"tracked,omitempty"`
	TrackedChanged bool                `json:"trackedChanged,omitempty"`
}

type clusterTrackedPayload struct {
	Document       string              `json:"doc"`
	Changed        bool                `json:"changed"`
	UpdateB64      string              `json:"update,omitempty"`
	Operations     []textops.Operation `json:"op,omitempty"`
	Before         string              `json:"before,omitempty"`
	After          string              `json:"after,omitempty"`
	Version        int64               `json:"v"`
	Tracked        []tracked.Ref       `json:"tracked,omitempty"`
	TrackedChanged bool                `json:"trackedChanged,omitempty"`
}

type clusterUploadedDocPayload struct {
	Document   projects.UploadedDocument `json:"doc"`
	Operations []textops.Operation       `json:"op,omitempty"`
}

type clusterCursorPayload struct {
	Position cursor `json:"pos"`
	Email    string `json:"email"`
	Name     string `json:"name"`
}

type clusterDisconnectPayload struct {
	Restricted bool `json:"restricted"`
}

type clusterMembershipPayload struct {
	Members        bool     `json:"members,omitempty"`
	Invites        bool     `json:"invites,omitempty"`
	AccessRequests bool     `json:"accessRequests,omitempty"`
	RevokedUser    string   `json:"revokedUser,omitempty"`
	ReconnectUsers []string `json:"reconnectUsers,omitempty"`
	PublicAccess   string   `json:"publicAccess,omitempty"`
	GuestsChanged  bool     `json:"guestsChanged,omitempty"`
	Deleted        bool     `json:"deleted,omitempty"`
}

// ConfigureCluster enables database-backed Socket.IO handshake tickets and
// PostgreSQL LISTEN/NOTIFY + outbox fan-out so multiple backend replicas share rooms.
func (s *Service) ConfigureCluster(db *sql.DB, databaseURL string) {
	s.db = db
	s.databaseURL = databaseURL
	if databaseURL != "" && s.lifetime != nil {
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.listenCluster(s.lifetime)
		}()
	}
}

func (s *Service) clusterEnabled() bool {
	return s.db != nil || s.notifyFn != nil
}

func (s *Service) listenCluster(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		_ = s.consumeCluster(ctx)
		timer := time.NewTimer(time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func (s *Service) consumeCluster(ctx context.Context) error {
	conn, err := pgx.Connect(ctx, s.databaseURL)
	if err != nil {
		return err
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = conn.Close(closeCtx)
	}()
	if _, err := conn.Exec(ctx, "LISTEN "+realtimeChannel); err != nil {
		return err
	}
	s.syncClusterOutbox(ctx)

	for {
		waitCtx, cancel := context.WithTimeout(ctx, clusterKeepaliveInterval)
		notification, err := conn.WaitForNotification(waitCtx)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, context.DeadlineExceeded) {
				pingCtx, cancelPing := context.WithTimeout(ctx, 5*time.Second)
				_, pingErr := conn.Exec(pingCtx, "SELECT 1")
				cancelPing()
				if pingErr != nil {
					return pingErr
				}
				s.pruneClusterOutbox(ctx)
				continue
			}
			return err
		}
		s.handleClusterPayload(ctx, notification.Payload)
	}
}

func (s *Service) syncClusterOutbox(ctx context.Context) {
	if s.db == nil {
		return
	}
	s.mu.Lock()
	seeded := s.clusterSeeded
	afterSeq := s.lastClusterSeq
	s.mu.Unlock()

	if !seeded {
		var currentMax int64
		if err := s.db.QueryRowContext(ctx, `SELECT coalesce(max(id), 0) FROM syntrofic_tex.realtime_cluster_events`).Scan(&currentMax); err == nil {
			s.mu.Lock()
			if !s.clusterSeeded {
				s.lastClusterSeq = currentMax
				s.clusterSeeded = true
			}
			s.mu.Unlock()
		}
		return
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, payload FROM syntrofic_tex.realtime_cluster_events
		 WHERE id > $1 AND origin <> $2
		 ORDER BY id ASC LIMIT 500`, afterSeq, s.instanceID)
	if err != nil {
		return
	}
	type outboxRow struct {
		id      int64
		payload []byte
	}
	var missed []outboxRow
	for rows.Next() {
		var r outboxRow
		if err := rows.Scan(&r.id, &r.payload); err != nil {
			_ = rows.Close()
			return
		}
		missed = append(missed, r)
	}
	_ = rows.Close()
	for _, r := range missed {
		if s.advanceClusterSeq(r.id) {
			s.dispatchClusterEnvelope(ctx, r.payload)
		}
	}
}

func (s *Service) advanceClusterSeq(seq int64) bool {
	if seq <= 0 {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.clusterSeeded && seq <= s.lastClusterSeq {
		return false
	}
	s.lastClusterSeq = seq
	s.clusterSeeded = true
	return true
}

func (s *Service) pruneClusterOutbox(ctx context.Context) {
	if s.db == nil {
		return
	}
	pruneCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	_, _ = s.db.ExecContext(pruneCtx, `
		DELETE FROM syntrofic_tex.realtime_cluster_events
		 WHERE id IN (
			SELECT id FROM syntrofic_tex.realtime_cluster_events
			 WHERE created_at < CURRENT_TIMESTAMP - interval '5 minutes'
			 LIMIT 128 FOR UPDATE SKIP LOCKED
		 )`)
}

func (s *Service) encodeClusterEnvelope(env clusterEnvelope) ([]byte, error) {
	env.Origin = s.instanceID
	data, err := json.Marshal(env)
	if err != nil {
		return nil, err
	}
	if len(data) <= maxClusterNotifyBytes {
		return data, nil
	}
	if env.Seq > 0 {
		return json.Marshal(clusterEnvelope{
			Seq:     env.Seq,
			Origin:  s.instanceID,
			Kind:    "outbox",
			Project: env.Project,
		})
	}
	return json.Marshal(clusterEnvelope{
		Origin:  s.instanceID,
		Kind:    "reconnect",
		Project: env.Project,
	})
}

func (s *Service) publishCluster(ctx context.Context, kind, project, clientID, authorID, event string, allowRestricted bool, payload any) {
	if !s.clusterEnabled() || project == "" {
		return
	}
	var encodedPayload json.RawMessage
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return
		}
		encodedPayload = raw
	}
	env := clusterEnvelope{
		Origin:          s.instanceID,
		Kind:            kind,
		Project:         project,
		ClientID:        clientID,
		AuthorID:        authorID,
		AllowRestricted: allowRestricted,
		Event:           event,
		Payload:         encodedPayload,
	}
	if s.notifyFn != nil {
		wire, err := s.encodeClusterEnvelope(env)
		if err != nil {
			return
		}
		_ = s.notifyFn(ctx, string(wire))
		return
	}
	if s.db == nil {
		return
	}
	base := ctx
	if base == nil {
		base = context.Background()
	}
	notifyCtx, cancel := context.WithTimeout(context.WithoutCancel(base), 3*time.Second)
	defer cancel()

	// Persist non-ephemeral events (or oversized events) in the cluster outbox for
	// lossless large-payload delivery and listener reconnect recovery.
	if kind != "cursor" {
		fullWire, err := json.Marshal(env)
		if err == nil {
			var seq int64
			if err := s.db.QueryRowContext(notifyCtx, `
				INSERT INTO syntrofic_tex.realtime_cluster_events (origin, project_id, payload)
				VALUES ($1, $2, $3) RETURNING id`, s.instanceID, project, fullWire).Scan(&seq); err == nil {
				env.Seq = seq
			}
		}
	}
	wire, err := s.encodeClusterEnvelope(env)
	if err != nil {
		return
	}
	_, _ = s.db.ExecContext(notifyCtx, `SELECT pg_notify($1, $2)`, realtimeChannel, string(wire))
}

func (s *Service) handleClusterPayload(ctx context.Context, raw string) {
	var env clusterEnvelope
	if json.Unmarshal([]byte(raw), &env) != nil {
		return
	}
	if env.Origin == s.instanceID || env.Project == "" {
		return
	}
	if !s.advanceClusterSeq(env.Seq) {
		return
	}
	if env.Kind == "outbox" && env.Seq > 0 && s.db != nil {
		var stored []byte
		fetchCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := s.db.QueryRowContext(fetchCtx, `SELECT payload FROM syntrofic_tex.realtime_cluster_events WHERE id = $1`, env.Seq).Scan(&stored)
		cancel()
		if err != nil {
			s.deliverReconnect(ctx, env.Project)
			return
		}
		s.dispatchClusterEnvelope(ctx, stored)
		return
	}
	s.dispatchDecodedEnvelope(ctx, env)
}

func (s *Service) dispatchClusterEnvelope(ctx context.Context, raw []byte) {
	var env clusterEnvelope
	if json.Unmarshal(raw, &env) != nil || env.Origin == s.instanceID || env.Project == "" {
		return
	}
	s.dispatchDecodedEnvelope(ctx, env)
}

func (s *Service) lockClusterProject(projectID string) func() {
	if s.projects == nil {
		return func() {}
	}
	return s.projects.LockProjectEvents(projectID)
}

func (s *Service) dispatchDecodedEnvelope(ctx context.Context, env clusterEnvelope) {
	switch env.Kind {
	case "reconnect":
		s.deliverReconnect(ctx, env.Project)
	case "ot":
		var p clusterOTPayload
		if json.Unmarshal(env.Payload, &p) == nil {
			var update []byte
			if p.UpdateB64 != "" {
				var err error
				update, err = base64.StdEncoding.DecodeString(p.UpdateB64)
				if err != nil {
					return
				}
			}
			unlock := s.lockClusterProject(env.Project)
			defer unlock()
			s.deliverOT(ctx, env.Project, env.ClientID, env.AuthorID, p.Document, p.Version, p.Operations, collaboration.CommitResult{
				Version: p.ResultVersion, Update: update, Tracked: p.Tracked, TrackedChanged: p.TrackedChanged,
			}, true)
		}
	case "wasm":
		var p clusterWasmPayload
		if json.Unmarshal(env.Payload, &p) == nil {
			update, err := base64.StdEncoding.DecodeString(p.UpdateB64)
			if err != nil {
				return
			}
			changed := true
			if p.Changed != nil {
				changed = *p.Changed
			}
			unlock := s.lockClusterProject(env.Project)
			defer unlock()
			s.deliverWasmOps(ctx, env.Project, env.ClientID, env.AuthorID, p.Document, update, collaboration.CommitResult{
				Version: p.Version, Changed: changed, Update: update, Before: p.Before, After: p.After, Tracked: p.Tracked, TrackedChanged: p.TrackedChanged,
			}, p.Operations, true)
		}
	case "uploaded_doc":
		unlock := s.lockClusterProject(env.Project)
		defer unlock()
		var wrapped clusterUploadedDocPayload
		if json.Unmarshal(env.Payload, &wrapped) == nil && wrapped.Document.ID != "" {
			s.deliverUploadedDocumentOps(ctx, env.Project, wrapped.Document, wrapped.Operations)
			return
		}
		var legacy projects.UploadedDocument
		if json.Unmarshal(env.Payload, &legacy) == nil && legacy.ID != "" {
			s.deliverUploadedDocument(ctx, env.Project, legacy)
		}
	case "tracked":
		var p clusterTrackedPayload
		if json.Unmarshal(env.Payload, &p) == nil {
			var update []byte
			if p.UpdateB64 != "" {
				var err error
				update, err = base64.StdEncoding.DecodeString(p.UpdateB64)
				if err != nil {
					return
				}
			}
			unlock := s.lockClusterProject(env.Project)
			defer unlock()
			s.deliverTrackedChangesOps(ctx, env.Project, p.Document, env.AuthorID, collaboration.CommitResult{
				Version: p.Version, Changed: p.Changed, Update: update, Before: p.Before, After: p.After, Tracked: p.Tracked, TrackedChanged: p.TrackedChanged,
			}, p.Operations)
		}
	case "project_event":
		var args []any
		if len(env.Payload) > 0 && json.Unmarshal(env.Payload, &args) != nil {
			return
		}
		unlock := s.lockClusterProject(env.Project)
		defer unlock()
		s.deliverProjectEvent(ctx, env.Project, env.Event, env.AllowRestricted, args...)
	case "membership":
		var p clusterMembershipPayload
		if json.Unmarshal(env.Payload, &p) == nil {
			s.deliverMembership(env.Project, projects.MembershipChange{
				Members: p.Members, Invites: p.Invites, AccessRequests: p.AccessRequests,
				RevokedUser: p.RevokedUser, ReconnectUsers: p.ReconnectUsers,
				PublicAccess: p.PublicAccess, GuestsChanged: p.GuestsChanged, Deleted: p.Deleted,
			})
		}
	case "cursor":
		var p clusterCursorPayload
		if json.Unmarshal(env.Payload, &p) == nil {
			s.deliverCursor(ctx, env.Project, env.ClientID, env.AuthorID, p.Email, p.Name, p.Position, true)
		}
	case "disconnect":
		var p clusterDisconnectPayload
		if json.Unmarshal(env.Payload, &p) == nil {
			s.deliverClientDisconnected(env.Project, env.ClientID, p.Restricted, true)
		}
	}
}

func (s *Service) roomPeers(projectID string) []*peer {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.rooms[projectID]
	if room == nil {
		return nil
	}
	peers := make([]*peer, 0, len(room.peers))
	for _, client := range room.peers {
		if client.ready {
			peers = append(peers, client)
		}
	}
	return peers
}

func (s *Service) deliverReconnect(ctx context.Context, projectID string) {
	for _, client := range s.roomPeers(projectID) {
		_ = sendEvent(ctx, client.socket, "reconnectGracefully")
	}
}

func (s *Service) storeTicket(ctx context.Context, session, projectID, userID string, expires time.Time) bool {
	if s.db != nil {
		_, _ = s.db.ExecContext(ctx, `
			DELETE FROM syntrofic_tex.realtime_tickets
			 WHERE session_id IN (
				SELECT session_id FROM syntrofic_tex.realtime_tickets
				 WHERE expires_at <= CURRENT_TIMESTAMP
				 LIMIT 64 FOR UPDATE SKIP LOCKED
			 )`)
		ttlSeconds := max(1, int(time.Until(expires).Round(time.Second)/time.Second))
		result, err := s.db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.realtime_tickets (session_id, project_id, user_id, expires_at)
			SELECT $1, $2, $3, CURRENT_TIMESTAMP + ($4 * interval '1 second')
			 WHERE (SELECT count(*) FROM syntrofic_tex.realtime_tickets WHERE expires_at > CURRENT_TIMESTAMP) < $5`,
			session, projectID, userID, ttlSeconds, maxHandshakes)
		if err != nil {
			return false
		}
		inserted, err := result.RowsAffected()
		return err == nil && inserted == 1
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	for id, item := range s.tickets {
		if item.expires.Before(now) {
			delete(s.tickets, id)
		}
	}
	if len(s.tickets) >= maxHandshakes {
		return false
	}
	s.tickets[session] = handshake{projectID, userID, expires}
	return true
}

func (s *Service) ticketProjectDB(ctx context.Context, id string) string {
	if s.db != nil {
		var projectID string
		err := s.db.QueryRowContext(ctx, `
			SELECT project_id FROM syntrofic_tex.realtime_tickets
			 WHERE session_id = $1 AND expires_at > CURRENT_TIMESTAMP`, id).Scan(&projectID)
		if err != nil {
			return ""
		}
		return projectID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.tickets[id]
	if !ok || time.Now().After(item.expires) {
		return ""
	}
	return item.project
}

func (s *Service) takeTicketDB(ctx context.Context, id, user string) (handshake, bool) {
	if s.db != nil {
		var item handshake
		err := s.db.QueryRowContext(ctx, `
			DELETE FROM syntrofic_tex.realtime_tickets
			 WHERE session_id = $1 AND user_id = $2 AND expires_at > CURRENT_TIMESTAMP
			 RETURNING project_id, user_id, expires_at`, id, user).Scan(&item.project, &item.user, &item.expires)
		if errors.Is(err, sql.ErrNoRows) || err != nil {
			return handshake{}, false
		}
		return item, true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.tickets[id]
	if !ok || item.user != user || time.Now().After(item.expires) {
		return handshake{}, false
	}
	delete(s.tickets, id)
	return item, true
}

func (s *Service) deliverClientDisconnected(projectID, clientID string, restricted, remote bool) {
	for _, other := range s.roomPeers(projectID) {
		if (!remote && other.id == clientID) || restricted || other.restricted {
			continue
		}
		_ = sendEvent(context.Background(), other.socket, "clientTracking.clientDisconnected", clientID)
	}
}

func (s *Service) deliverCursor(ctx context.Context, projectID, clientID, userID, email, name string, position cursor, remote bool) {
	entry := map[string]any{
		"id": clientID, "user_id": userID, "email": email,
		"name": name, "doc_id": position.DocumentID, "row": position.Row, "column": position.Column,
	}
	for _, other := range s.roomPeers(projectID) {
		if (!remote && other.id == clientID) || other.restricted {
			continue
		}
		_ = sendEvent(ctx, other.socket, "clientTracking.clientUpdated", entry)
	}
}

func (s *Service) deliverOT(ctx context.Context, projectID, sourceID, rawAuthor, document string, version int64, ops []textops.Operation, result collaboration.CommitResult, remote bool) {
	for _, other := range s.roomPeers(projectID) {
		if !remote && other.id == sourceID {
			continue
		}
		if !s.activeSession(ctx, other) {
			continue
		}
		if _, err := s.projects.ReadDocument(ctx, other.user.ID, other.project, document); err != nil {
			continue
		}
		author := other.visibleAuthor(rawAuthor)
		if s.isWasmPeer(other, document) && len(result.Update) > 0 {
			s.sendWasmUpdate(ctx, other, document, result.Version, result.Update, author)
		} else {
			_ = sendEvent(ctx, other.socket, "otUpdateApplied", map[string]any{
				"v": version, "doc": document, "op": ops,
				"meta": map[string]string{"source": sourceID, "user_id": author},
			})
		}
		s.sendTrackedChanges(ctx, other, document, result)
	}
}

func toClusterMembershipPayload(c projects.MembershipChange) clusterMembershipPayload {
	return clusterMembershipPayload{
		Members: c.Members, Invites: c.Invites, AccessRequests: c.AccessRequests,
		RevokedUser: c.RevokedUser, ReconnectUsers: c.ReconnectUsers,
		PublicAccess: c.PublicAccess, GuestsChanged: c.GuestsChanged, Deleted: c.Deleted,
	}
}

func closeSocketEnded(ctx context.Context, client *peer) {
	_ = sendEvent(ctx, client.socket, "project:access:revoked")
	_ = client.socket.Close(websocket.StatusPolicyViolation, "project access ended")
}
