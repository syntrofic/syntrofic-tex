package realtime

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/syntrofic/syntrofic-tex/backend/internal/annotations"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration/textops"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/siteops"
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
	LockProjectEvents(string) func()
	ResolveProjectGuest(context.Context, *http.Request, string) (auth.ProjectGuest, error)
}

type Service struct {
	projects        projectReader
	documents       *collaboration.Store
	review          *annotations.Service
	identity        *auth.Service
	lifetime        context.Context
	maintenance     *siteops.Service
	maintenanceWake chan struct{}
	peerWake        chan struct{}
	db              *sql.DB
	databaseURL     string
	instanceID      string
	notifyFn        func(context.Context, string) error

	mu             sync.Mutex
	wg             sync.WaitGroup
	tickets        map[string]handshake
	rooms          map[string]*room
	lastClusterSeq int64
	clusterSeeded  bool
}

type room struct {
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
	id, project          string
	user                 auth.User
	socket               *websocket.Conn
	position             *cursor
	room                 *room
	request              *http.Request
	wasmDocs             map[string]bool
	restricted           bool
	guest                bool
	ready                bool
	disconnectGeneration int64
	disconnectDeadline   time.Time
	maintenanceWrites    sync.Mutex
}

func New(ctx context.Context, projects projectReader, documents *collaboration.Store, identity *auth.Service) *Service {
	if ctx == nil {
		ctx = context.Background()
	}
	return &Service{
		projects: projects, documents: documents, identity: identity, lifetime: ctx,
		maintenanceWake: make(chan struct{}, 1), peerWake: make(chan struct{}, 1),
		instanceID: rand.Text(), tickets: make(map[string]handshake), rooms: make(map[string]*room),
	}
}

func (s *Service) baseContext() context.Context {
	if s.lifetime == nil {
		return context.Background()
	}
	return s.lifetime
}

// Wait blocks until background realtime maintenance and cluster listeners exit.
func (s *Service) Wait() {
	if s != nil {
		s.wg.Wait()
	}
}

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /socket.io/1/{$}", s.handshake)
	mux.HandleFunc("GET /socket.io/1/websocket/{session}", s.upgrade)
	s.registerProjectState(mux)
}

func (s *Service) handshake(w http.ResponseWriter, r *http.Request) {
	if _, ok := s.admitEditor(w, r); !ok {
		return
	}
	projectID := r.URL.Query().Get("projectId")
	user, _, ok := s.socketUser(r, projectID)
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	if _, err := s.projects.OpenProject(r.Context(), user.ID, projectID); err != nil {
		http.NotFound(w, r)
		return
	}
	now := time.Now()
	session := rand.Text()
	if !s.storeTicket(r.Context(), session, projectID, user.ID, now.Add(handshakeLifetime)) {
		http.Error(w, "editor connection busy", http.StatusServiceUnavailable)
		return
	}

	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(session + ":60:60:websocket"))
}

func (s *Service) takeTicket(ctx context.Context, id, user string) (handshake, bool) {
	return s.takeTicketDB(ctx, id, user)
}

func (s *Service) ticketProject(ctx context.Context, id string) string {
	return s.ticketProjectDB(ctx, id)
}

func (s *Service) socketUser(r *http.Request, projectID string) (auth.User, bool, bool) {
	if user, ok := auth.CurrentUser(r.Context()); ok {
		return user, false, true
	}
	guest, err := s.projects.ResolveProjectGuest(r.Context(), r, projectID)
	return auth.User{ID: guest.UserID}, true, err == nil
}

func (s *Service) activeSession(ctx context.Context, client *peer) bool {
	if !client.guest {
		return s.identity.SessionActive(ctx, client.request, client.user.ID)
	}
	guest, err := s.projects.ResolveProjectGuest(ctx, client.request, client.project)
	return err == nil && guest.UserID == client.user.ID
}

func (client *peer) authorID() string {
	if client.guest {
		return ""
	}
	return client.user.ID
}

func (s *Service) upgrade(w http.ResponseWriter, r *http.Request) {
	admission, open := s.admitEditor(w, r)
	if !open {
		return
	}
	session := r.PathValue("session")
	user, guest, ok := s.socketUser(r, s.ticketProject(r.Context(), session))
	if !ok {
		http.Error(w, "authentication required", http.StatusUnauthorized)
		return
	}
	ticket, ok := s.takeTicket(r.Context(), session, user.ID)
	if !ok {
		http.NotFound(w, r)
		return
	}
	unlock := s.projects.LockProjectEvents(ticket.project)
	project, err := s.projects.OpenProject(r.Context(), user.ID, ticket.project)
	if err != nil {
		unlock()
		http.NotFound(w, r)
		return
	}
	payload, err := s.projectReviewPayload(r.Context(), project)
	if err != nil {
		unlock()
		http.Error(w, "project review is unavailable", http.StatusServiceUnavailable)
		return
	}

	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		unlock()
		return
	}
	defer conn.CloseNow()
	conn.SetReadLimit(12 << 20)

	client := &peer{id: session, project: ticket.project, user: user, socket: conn, request: r,
		wasmDocs: make(map[string]bool), restricted: project.RestrictedTokenMember, guest: guest,
		disconnectGeneration: admission.DisconnectGeneration}
	s.join(client)
	defer s.leave(client)

	if sendPacket(r.Context(), conn, "1::") != nil ||
		sendEvent(r.Context(), conn, "joinProjectResponse", map[string]any{
			"publicId":         session,
			"project":          payload,
			"permissionsLevel": project.PrivilegeLevel,
			"protocolVersion":  2,
		}) != nil {
		unlock()
		return
	}
	s.mu.Lock()
	client.ready = true
	s.mu.Unlock()
	s.signalPeerReady()
	unlock()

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
		if err := s.dispatch(ctx, client, event, ack); err != nil {
			return
		}
	}
}

func (s *Service) dispatch(ctx context.Context, client *peer, event wireEvent, ack string) error {
	// A peer must receive its initial document state before any updates for
	// that subscription. Text writes hold the same lock until they publish.
	if event.Name == "joinDoc" {
		unlock := s.projects.LockProjectEvents(client.project)
		defer unlock()
	}
	response := s.handle(ctx, client, event)
	if ack == "" {
		return nil
	}
	return sendAck(ctx, client.socket, ack, response...)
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
			authorized := s.activeSession(check, client)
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
		return s.joinDocument(ctx, client, event.Args)
	case "applyOtUpdate":
		return s.applyText(ctx, client, event.Args)
	case "applyWasmUpdate":
		return s.applyWasm(ctx, client, event.Args)
	case "clientTracking.getConnectedUsers":
		if !s.activeSession(ctx, client) {
			return editorError("editor session expired")
		}
		if client.restricted {
			return []any{nil, []any{}}
		}
		return []any{nil, s.users(client.project)}
	case "clientTracking.updatePosition":
		if !s.activeSession(ctx, client) {
			return editorError("editor session expired")
		}
		if client.restricted {
			return nil
		}
		var position cursor
		if len(event.Args) != 1 || json.Unmarshal(event.Args[0], &position) != nil || position.Row < 0 || position.Column < 0 {
			return editorError("invalid position")
		}
		if position.DocumentID != "" {
			if _, err := s.projects.ReadDocument(ctx, client.user.ID, client.project, position.DocumentID); err != nil {
				return editorError("document is unavailable")
			}
		}
		s.setPosition(ctx, client, position)
		return nil
	case "leaveDoc":
		var document string
		if len(event.Args) == 1 && json.Unmarshal(event.Args[0], &document) == nil {
			s.mu.Lock()
			delete(client.wasmDocs, document)
			s.mu.Unlock()
		}
		return nil
	default:
		return editorError("editor event is unavailable")
	}
}

func (s *Service) applyText(ctx context.Context, client *peer, args []json.RawMessage) []any {
	if !s.activeSession(ctx, client) {
		return editorError("editor session expired")
	}
	var document string
	var update struct {
		Document   string              `json:"doc"`
		Version    *int64              `json:"v"`
		Operations []textops.Operation `json:"op"`
	}
	if len(args) != 2 || json.Unmarshal(args[0], &document) != nil || document == "" ||
		json.Unmarshal(args[1], &update) != nil || update.Version == nil ||
		(update.Document != "" && update.Document != document) {
		return editorError("invalid document edit")
	}
	entry, err := s.projects.ReadDocument(ctx, client.user.ID, client.project, document)
	if err != nil || (entry.Role != "owner" && entry.Role != "readAndWrite" && entry.Role != "review") {
		return editorError("cannot edit this document")
	}

	unlock := s.projects.LockProjectEvents(client.project)
	defer unlock()
	result, err := s.documents.CommitTextOperations(ctx, collaboration.Name(client.project, document),
		client.user.ID, *update.Version, update.Operations)
	if errors.Is(err, collaboration.ErrTextVersionChanged) {
		return editorError("document version needs a fresh connection")
	}
	if err != nil {
		return editorError("document edit was not saved")
	}

	_ = sendEvent(ctx, client.socket, "otUpdateApplied",
		map[string]any{"v": *update.Version, "doc": document})
	s.sendTrackedChanges(ctx, client, document, result)
	rawAuthor := client.authorID()
	s.deliverOT(ctx, client.project, client.id, rawAuthor, document, *update.Version, update.Operations, result, false)
	var updateB64 string
	if len(result.Update) > 0 {
		updateB64 = base64.StdEncoding.EncodeToString(result.Update)
	}
	s.publishCluster(ctx, "ot", client.project, client.id, rawAuthor, "", false, clusterOTPayload{
		Document:       document,
		Version:        *update.Version,
		Operations:     update.Operations,
		ResultVersion:  result.Version,
		UpdateB64:      updateB64,
		Tracked:        result.Tracked,
		TrackedChanged: result.TrackedChanged,
	})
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
	s.mu.Unlock()
	s.deliverClientDisconnected(client.project, client.id, client.restricted, false)
	s.publishCluster(context.Background(), "disconnect", client.project, client.id, "", "", false, clusterDisconnectPayload{
		Restricted: client.restricted,
	})
}

func (s *Service) users(project string) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	room := s.rooms[project]
	if room == nil {
		return []map[string]any{}
	}
	online := make([]map[string]any, 0, len(room.peers))
	for _, person := range room.peers {
		if !person.ready || person.restricted {
			continue
		}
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
	s.mu.Unlock()
	name := strings.TrimSpace(client.user.FirstName + " " + client.user.LastName)
	s.deliverCursor(ctx, client.project, client.id, client.user.ID, client.user.Email, name, position, false)
	s.publishCluster(ctx, "cursor", client.project, client.id, client.user.ID, "", false, clusterCursorPayload{
		Position: position,
		Email:    client.user.Email,
		Name:     name,
	})
}

func (client *peer) visibleAuthor(id string) string {
	if client.restricted {
		return ""
	}
	return id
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
		lines[i] = wireText(line)
	}
	return lines
}

func wireText(text string) string {
	var encoded strings.Builder
	for _, value := range []byte(text) {
		encoded.WriteRune(rune(value))
	}
	return encoded.String()
}
