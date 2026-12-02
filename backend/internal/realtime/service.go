package realtime

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const (
	handshakeLifetime = 30 * time.Second
	heartbeatPeriod   = 20 * time.Second
	idleTimeout       = 75 * time.Second
	maxHandshakes     = 4096
)

type projectReader interface {
	OpenProject(context.Context, string, string) (projects.ProjectView, error)
	ReadDocument(context.Context, string, string, string) (projects.Document, error)
	Snapshot(context.Context, string, string) (projects.Snapshot, error)
}

type Service struct {
	projects  projectReader
	documents *collaboration.Store
	identity  *auth.Service
	lifetime  context.Context

	mu      sync.Mutex
	tickets map[string]handshake
	rooms   map[string]*room
}

type room struct {
	edits sync.Mutex
	peers map[string]*peer
}

type handshake struct {
	project, user string
	expires       time.Time
}

type cursor struct {
	DocumentID string `json:"doc_id"`
	Row        int    `json:"row"`
	Column     int    `json:"column"`
}

type peer struct {
	id, project string
	user        auth.User
	socket      *websocket.Conn
	position    *cursor
	room        *room
	request     *http.Request
}

func New(ctx context.Context, projects projectReader, documents *collaboration.Store, identity *auth.Service) *Service {
	return &Service{
		projects: projects, documents: documents, identity: identity, lifetime: ctx,
		tickets: make(map[string]handshake), rooms: make(map[string]*room),
	}
}

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /socket.io/1/{$}", s.handshake)
	mux.HandleFunc("GET /socket.io/1/websocket/{session}", s.upgrade)
	mux.HandleFunc("POST /project/{projectID}/flush", s.flush)
	mux.HandleFunc("GET /project/{projectID}/latest/history", s.latest)
	mux.HandleFunc("GET /project/{projectID}/changes/users", s.authors)
	mux.HandleFunc("GET /project/{projectID}/blob/{hash}", s.blob)
}

func (s *Service) handshake(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.CurrentUser(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	projectID := r.URL.Query().Get("projectId")
	if _, err := s.projects.OpenProject(r.Context(), user.ID, projectID); err != nil {
		http.NotFound(w, r)
		return
	}
	now := time.Now()
	session := rand.Text()
	s.mu.Lock()
	for id, item := range s.tickets {
		if item.expires.Before(now) {
			delete(s.tickets, id)
		}
	}
	if len(s.tickets) >= maxHandshakes {
		s.mu.Unlock()
		http.Error(w, "editor connection busy", http.StatusServiceUnavailable)
		return
	}
	s.tickets[session] = handshake{projectID, user.ID, now.Add(handshakeLifetime)}
	s.mu.Unlock()

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(session + ":60:60:websocket"))
}

func (s *Service) takeTicket(id, user string) (handshake, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	item, ok := s.tickets[id]
	if !ok || item.user != user || time.Now().After(item.expires) {
		return handshake{}, false
	}
	delete(s.tickets, id)
	return item, true
}

func (s *Service) upgrade(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.CurrentUser(r.Context())
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	session := r.PathValue("session")
	ticket, ok := s.takeTicket(session, user.ID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	project, err := s.projects.OpenProject(r.Context(), user.ID, ticket.project)
	if err != nil {
		http.NotFound(w, r)
		return
	}

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(1 << 20)

	client := &peer{id: session, project: ticket.project, user: user, socket: conn, request: r}
	s.join(client)
	defer s.leave(client)

	if sendPacket(r.Context(), conn, "1::") != nil ||
		sendEvent(r.Context(), conn, "joinProjectResponse", map[string]any{
			"publicId":         session,
			"project":          project,
			"permissionsLevel": project.PrivilegeLevel,
			"protocolVersion":  2,
		}) != nil {
		return
	}

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stopShutdown := context.AfterFunc(s.lifetime, cancel)
	defer stopShutdown()
	go s.heartbeat(ctx, client)
	for {
		readCtx, cancelRead := context.WithTimeout(ctx, idleTimeout)
		kind, message, err := conn.Read(readCtx)
		cancelRead()
		if err != nil || kind != websocket.MessageText || string(message) == "0::" {
			return
		}

		event, ack, ok := readEvent(string(message))
		if !ok {
			continue
		}
		args := s.handle(ctx, client, event)
		if ack != "" {
			if err := sendAck(ctx, conn, ack, args...); err != nil {
				return
			}
		}
	}
}

func (s *Service) heartbeat(ctx context.Context, client *peer) {
	ticker := time.NewTicker(heartbeatPeriod)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			check, cancel := context.WithTimeout(ctx, 5*time.Second)
			authorized := s.identity.SessionActive(check, client.request, client.user.ID)
			_, err := s.projects.OpenProject(check, client.user.ID, client.project)
			cancel()
			if !authorized || err != nil || sendPacket(ctx, client.socket, "2::") != nil {
				_ = client.socket.Close(websocket.StatusPolicyViolation, "editor access ended")
				return
			}
		}
	}
}

func (s *Service) handle(ctx context.Context, client *peer, event wireEvent) []any {
	switch event.Name {
	case "joinDoc":
		if !s.identity.SessionActive(ctx, client.request, client.user.ID) {
			return editorError("editor session expired")
		}
		var id string
		if len(event.Args) == 0 || json.Unmarshal(event.Args[0], &id) != nil {
			return editorError("invalid document")
		}
		document, err := s.projects.ReadDocument(ctx, client.user.ID, client.project, id)
		if err != nil {
			return editorError("document is unavailable")
		}
		if len(event.Args) > 1 && len(event.Args[1]) > 0 && event.Args[1][0] != '{' {
			var version int64
			if json.Unmarshal(event.Args[1], &version) != nil || (version != -1 && version != document.Version) {
				return editorError("document version needs a fresh connection")
			}
		}
		return []any{nil, wireLines(document.Content), document.Version, []any{},
			map[string]any{"comments": []any{}, "changes": []any{}},
			"sharejs-text-ot", map[string]bool{"canSkipLeaveDoc": true}}
	case "applyOtUpdate":
		return s.applyText(ctx, client, event.Args)
	case "clientTracking.getConnectedUsers":
		return []any{nil, s.users(client.project)}
	case "clientTracking.updatePosition":
		var position cursor
		if len(event.Args) != 1 || json.Unmarshal(event.Args[0], &position) != nil || position.Row < 0 || position.Column < 0 {
			return editorError("invalid position")
		}
		if _, err := s.projects.ReadDocument(ctx, client.user.ID, client.project, position.DocumentID); err != nil {
			return editorError("document is unavailable")
		}
		s.setPosition(ctx, client, position)
		return nil
	case "leaveDoc":
		return nil
	default:
		return editorError("editor event is unavailable")
	}
}

func (s *Service) applyText(ctx context.Context, client *peer, args []json.RawMessage) []any {
	if !s.identity.SessionActive(ctx, client.request, client.user.ID) {
		return editorError("editor session expired")
	}
	var document string
	var update struct {
		Document   string                        `json:"doc"`
		Version    *int64                        `json:"v"`
		Operations []collaboration.TextOperation `json:"op"`
	}
	if len(args) != 2 || json.Unmarshal(args[0], &document) != nil || document == "" ||
		json.Unmarshal(args[1], &update) != nil || update.Version == nil ||
		(update.Document != "" && update.Document != document) {
		return editorError("invalid document edit")
	}
	entry, err := s.projects.ReadDocument(ctx, client.user.ID, client.project, document)
	if err != nil || (entry.Role != "owner" && entry.Role != "readAndWrite") {
		return editorError("cannot edit this document")
	}

	// The project row serializes writes, and this room lock keeps the
	// published versions in the same order for connected peers.
	client.room.edits.Lock()
	defer client.room.edits.Unlock()
	err = s.documents.ApplyTextOperations(ctx, collaboration.Name(client.project, document),
		client.user.ID, *update.Version, update.Operations)
	if errors.Is(err, collaboration.ErrTextVersionChanged) {
		return editorError("document version needs a fresh connection")
	}
	if err != nil {
		return editorError("document edit was not saved")
	}

	_ = sendEvent(ctx, client.socket, "otUpdateApplied",
		map[string]any{"v": *update.Version, "doc": document})
	s.mu.Lock()
	others := s.audience(client)
	s.mu.Unlock()
	for _, other := range others {
		if !s.identity.SessionActive(ctx, other.request, other.user.ID) {
			continue
		}
		if _, err := s.projects.ReadDocument(ctx, other.user.ID, other.project, document); err != nil {
			continue
		}
		_ = sendEvent(ctx, other.socket, "otUpdateApplied", map[string]any{
			"v": *update.Version, "doc": document, "op": update.Operations,
			"meta": map[string]string{"source": client.id, "user_id": client.user.ID},
		})
	}
	return nil
}

func (s *Service) join(client *peer) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rooms[client.project] == nil {
		s.rooms[client.project] = &room{peers: make(map[string]*peer)}
	}
	client.room = s.rooms[client.project]
	client.room.peers[client.id] = client
}

func (s *Service) leave(client *peer) {
	s.mu.Lock()
	delete(client.room.peers, client.id)
	if len(client.room.peers) == 0 {
		delete(s.rooms, client.project)
	}
	others := s.audience(client)
	s.mu.Unlock()
	for _, other := range others {
		_ = sendEvent(context.Background(), other.socket, "clientTracking.clientDisconnected", client.id)
	}
}

func (s *Service) audience(client *peer) []*peer {
	var others []*peer
	for id, other := range client.room.peers {
		if id != client.id {
			others = append(others, other)
		}
	}
	return others
}

func (s *Service) users(project string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	online := make([]map[string]any, 0, len(s.rooms[project].peers))
	for _, person := range s.rooms[project].peers {
		online = append(online, map[string]any{
			"client_id":  person.id,
			"user_id":    person.user.ID,
			"email":      person.user.Email,
			"first_name": person.user.FirstName,
			"last_name":  person.user.LastName,
			"cursorData": person.position,
		})
	}
	return online
}

func (s *Service) setPosition(ctx context.Context, client *peer, position cursor) {
	s.mu.Lock()
	client.position = &position
	others := s.audience(client)
	s.mu.Unlock()
	entry := map[string]any{
		"id": client.id, "user_id": client.user.ID, "email": client.user.Email,
		"name":   strings.TrimSpace(client.user.FirstName + " " + client.user.LastName),
		"doc_id": position.DocumentID, "row": position.Row, "column": position.Column,
	}
	for _, other := range others {
		_ = sendEvent(ctx, other.socket, "clientTracking.clientUpdated", entry)
	}
}

func sendPacket(ctx context.Context, conn *websocket.Conn, frame string) error {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	return conn.Write(ctx, websocket.MessageText, []byte(frame))
}

type wireEvent struct {
	Name string            `json:"name"`
	Args []json.RawMessage `json:"args"`
}

func readEvent(message string) (wireEvent, string, bool) {
	var event wireEvent
	fields := strings.SplitN(message, ":", 4)
	if len(fields) != 4 || fields[0] != "5" || fields[2] != "" {
		return event, "", false
	}
	ack := strings.TrimSuffix(fields[1], "+")
	if ack != "" {
		if _, err := strconv.ParseUint(ack, 10, 32); err != nil {
			return event, "", false
		}
	}
	return event, ack, json.Unmarshal([]byte(fields[3]), &event) == nil
}

func sendEvent(ctx context.Context, conn *websocket.Conn, name string, args ...any) error {
	event, err := json.Marshal(struct {
		Name string `json:"name"`
		Args []any  `json:"args"`
	}{name, args})
	if err != nil {
		return err
	}
	return sendPacket(ctx, conn, "5:::"+string(event))
}

func sendAck(ctx context.Context, conn *websocket.Conn, ack string, args ...any) error {
	if args == nil {
		args = []any{}
	}
	data, err := json.Marshal(args)
	if err != nil {
		return err
	}
	return sendPacket(ctx, conn, "6:::"+ack+"+"+string(data))
}

func editorError(message string) []any {
	return []any{map[string]string{"message": message}}
}

func wireLines(text string) []string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		var encoded strings.Builder
		for _, value := range []byte(line) {
			encoded.WriteRune(rune(value))
		}
		lines[i] = encoded.String()
	}
	return lines
}
