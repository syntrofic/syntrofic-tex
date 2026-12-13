package collab

import (
	"context"
	"database/sql"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf16"

	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const (
	chatNewMessageEvent    = "new-chat-message"
	chatEditMessageEvent   = "edit-global-message"
	chatDeleteMessageEvent = "delete-global-message"
	chatPageSize           = 50
)

var errChatRateLimit = errors.New("chat message rate limit reached")

type ChatService struct {
	db      *sql.DB
	publish func(context.Context, string, string, ...any)
}

func NewChatService(db *sql.DB, publish func(context.Context, string, string, ...any)) *ChatService {
	return &ChatService{db: db, publish: publish}
}

type chatMessage struct {
	ID        string       `json:"id"`
	UserID    string       `json:"user_id,omitempty"`
	User      collaborator `json:"user"`
	Timestamp int64        `json:"timestamp"`
	EditedAt  *int64       `json:"edited_at,omitempty"`
	Content   string       `json:"content"`
}

type chatAccess struct {
	project string
	user    string
	role    string
}

type ChatMessageSummary struct {
	Author    *string `json:"author"`
	Content   string  `json:"content"`
	Timestamp string  `json:"timestamp"`
}

type ChatMessagePage struct {
	Messages []ChatMessageSummary `json:"messages"`
	Before   *int64               `json:"before"`
}

func (s *ChatService) Register(router *http.ServeMux) {
	router.HandleFunc("GET /project/{projectID}/messages", s.handle(s.list))
	router.HandleFunc("POST /project/{projectID}/messages", s.handle(s.send))
	router.HandleFunc("POST /project/{projectID}/messages/{messageID}/edit", s.handle(s.edit))
	router.HandleFunc("DELETE /project/{projectID}/messages/{messageID}", s.handle(s.delete))
}

func (s *ChatService) Messages(ctx context.Context, userID, projectID string, before *int64) (ChatMessagePage, error) {
	if before != nil && *before < 0 {
		return ChatMessagePage{}, projects.ErrInvalid
	}
	result, err := s.transaction(ctx, chatAccess{project: projectID, user: userID}, false, func(tx *sql.Tx, _ chatAccess) (chatResponse, error) {
		messages, err := readChatMessages(ctx, tx, projectID, chatPageSize, before)
		return chatResponse{messages: messages}, err
	})
	if err != nil {
		return ChatMessagePage{}, err
	}
	page := ChatMessagePage{Messages: make([]ChatMessageSummary, 0, len(result.messages))}
	for _, msg := range result.messages {
		value := ChatMessageSummary{Content: msg.Content, Timestamp: time.UnixMilli(msg.Timestamp).UTC().Format("2006-01-02T15:04:05.000Z")}
		if email := msg.User.Email; email != "" {
			person := email
			if name := strings.TrimSpace(msg.User.FirstName + " " + msg.User.LastName); name != "" {
				person = name + " <" + email + ">"
			}
			value.Author = &person
		}
		page.Messages = append(page.Messages, value)
	}
	if len(result.messages) == chatPageSize {
		page.Before = &result.messages[chatPageSize-1].Timestamp
	}
	return page, nil
}

func (s *ChatService) Send(ctx context.Context, userID, projectID, content string) error {
	if !validChatContent(content) {
		return projects.ErrInvalid
	}
	a := chatAccess{project: projectID, user: userID}
	result, err := s.transaction(ctx, a, true, func(tx *sql.Tx, locked chatAccess) (chatResponse, error) {
		return sendChatMessage(ctx, tx, locked, chatInput{Content: content})
	})
	if err == nil {
		s.publishMessage(ctx, projectID, result)
	}
	return err
}

func (s *ChatService) publishMessage(ctx context.Context, projectID string, result chatResponse) {
	if s.publish == nil {
		return
	}
	send, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	s.publish(send, projectID, result.event, result.payload)
}

type chatResponse struct {
	messages []chatMessage
	event    string
	payload  any
}

type chatInput struct {
	Content  string  `json:"content"`
	ClientID *string `json:"client_id"`
}

type chatAction func(*http.Request, *sql.Tx, chatAccess, chatInput) (chatResponse, error)

func (s *ChatService) handle(route chatAction) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := iam.UserID(r.Context())
		if !ok {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		project := r.PathValue("projectID")
		message := r.PathValue("messageID")
		if !kernel.ValidObjectID(project) || (message != "" && !kernel.ValidObjectID(message)) {
			http.NotFound(w, r)
			return
		}
		isNewMessage := r.Method == http.MethodPost && message == ""
		var input chatInput
		if r.Method == http.MethodPost {
			var err error
			input, err = httpapp.DecodeJSONStrict[chatInput](w, r, 96<<10)
			if err != nil || !validChatContent(input.Content) || (!isNewMessage && input.ClientID != nil) {
				writeChatError(w, r, projects.ErrInvalid)
				return
			}
		}
		result, err := s.transaction(r.Context(), chatAccess{project: project, user: user}, isNewMessage, func(tx *sql.Tx, locked chatAccess) (chatResponse, error) {
			return route(r, tx, locked, input)
		})
		if err != nil {
			writeChatError(w, r, err)
			return
		}
		if result.event == "" {
			_ = httpapp.WriteJSON(w, http.StatusOK, result.messages)
			return
		}
		s.publishMessage(r.Context(), project, result)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *ChatService) transaction(ctx context.Context, a chatAccess, send bool, run func(*sql.Tx, chatAccess) (chatResponse, error)) (chatResponse, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return chatResponse{}, err
	}
	defer tx.Rollback()
	action, lock := projects.ActionViewChat, projects.ProjectShareLock
	if send {
		action, lock = projects.ActionWriteChat, projects.ProjectWriteLock
	}
	grant, err := projects.AuthorizeActionTx(ctx, tx, a.project, a.user, action, lock)
	if err != nil {
		return chatResponse{}, err
	}
	a.role = grant.Role
	result, err := run(tx, a)
	if err != nil {
		return chatResponse{}, err
	}
	return result, tx.Commit()
}

func readChatMessages(ctx context.Context, tx *sql.Tx, project string, limit int, before *int64) ([]chatMessage, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT id, content, sent_at, edited_at, coalesce(user_id, '')
		  FROM syntrofic_tex.project_chat_messages
		 WHERE project_id = $1 AND ($2::bigint IS NULL OR sent_at < $2)
		 ORDER BY sent_at DESC LIMIT $3`, project, before, limit)
	if err != nil {
		return nil, err
	}
	messages := make([]chatMessage, 0, limit)
	userSet := make(map[string]struct{})
	for rows.Next() {
		var m chatMessage
		var uid string
		if err := rows.Scan(&m.ID, &m.Content, &m.Timestamp, &m.EditedAt, &uid); err != nil {
			_ = rows.Close()
			return nil, err
		}
		m.UserID = uid
		if uid != "" {
			userSet[uid] = struct{}{}
		}
		messages = append(messages, m)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	profiles, err := iam.LookupProfiles(ctx, tx, slices.Sorted(maps.Keys(userSet)))
	if err != nil {
		return nil, err
	}
	for i := range messages {
		if p, ok := profiles[messages[i].UserID]; ok {
			messages[i].User = profileToCollaborator(p)
		} else {
			messages[i].UserID = ""
		}
	}
	return messages, nil
}

func takeChatSendSlot(ctx context.Context, tx *sql.Tx, user string) error {
	result, err := tx.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_chat_send_limits AS limits (user_id, started_at, messages)
		VALUES ($1, CURRENT_TIMESTAMP, 1)
		ON CONFLICT (user_id) DO UPDATE SET
		  started_at = CASE WHEN limits.started_at + interval '1 minute' <= CURRENT_TIMESTAMP
		               THEN CURRENT_TIMESTAMP ELSE limits.started_at END,
		  messages = CASE WHEN limits.started_at + interval '1 minute' <= CURRENT_TIMESTAMP
		             THEN 1 ELSE limits.messages + 1 END
		WHERE limits.started_at + interval '1 minute' <= CURRENT_TIMESTAMP OR limits.messages < 100`, user)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return errChatRateLimit
	}
	return nil
}

func createChatMessage(ctx context.Context, tx *sql.Tx, a chatAccess, content string) (chatMessage, error) {
	if err := takeChatSendSlot(ctx, tx, a.user); err != nil {
		return chatMessage{}, err
	}
	m := chatMessage{ID: kernel.NewObjectID(), UserID: a.user, Content: content}
	// Allocate strictly monotonic timestamps so millisecond-paginated browser polling never skips ties.
	if err := tx.QueryRowContext(ctx, `
		WITH now_ms AS (
		    SELECT (extract(epoch FROM clock_timestamp()) * 1000)::bigint AS ts
		)
		INSERT INTO syntrofic_tex.project_chat_messages (project_id, id, user_id, content, sent_at)
		SELECT $1, $2, $3, $4, greatest(now_ms.ts, coalesce((
		    SELECT sent_at+1 FROM syntrofic_tex.project_chat_messages
		    WHERE project_id = $1 ORDER BY sent_at DESC LIMIT 1
		), now_ms.ts))
		FROM now_ms
		RETURNING sent_at`,
		a.project, m.ID, a.user, content).Scan(&m.Timestamp); err != nil {
		return chatMessage{}, err
	}
	person, err := loadCollaborator(ctx, tx, a.user)
	if err != nil {
		return chatMessage{}, err
	}
	m.User = person
	return m, nil
}

func (s *ChatService) list(r *http.Request, tx *sql.Tx, a chatAccess, _ chatInput) (chatResponse, error) {
	query := r.URL.Query()
	limit := 50
	if input := query.Get("limit"); input != "" {
		count, err := strconv.Atoi(input)
		if err != nil || count < 1 {
			return chatResponse{}, projects.ErrInvalid
		}
		limit = min(count, 1000)
	}
	var before *int64
	if input := query.Get("before"); input != "" {
		timestamp, err := strconv.ParseInt(input, 10, 64)
		if err != nil || timestamp < 0 {
			return chatResponse{}, projects.ErrInvalid
		}
		before = &timestamp
	}
	messages, err := readChatMessages(r.Context(), tx, a.project, limit, before)
	return chatResponse{messages: messages}, err
}

func (s *ChatService) send(r *http.Request, tx *sql.Tx, a chatAccess, input chatInput) (chatResponse, error) {
	return sendChatMessage(r.Context(), tx, a, input)
}

func sendChatMessage(ctx context.Context, tx *sql.Tx, a chatAccess, input chatInput) (chatResponse, error) {
	created, err := createChatMessage(ctx, tx, a, input.Content)
	if err != nil {
		return chatResponse{}, err
	}
	payload := struct {
		chatMessage
		ClientID *string `json:"clientId,omitempty"`
		RoomID   string  `json:"room_id"`
	}{created, input.ClientID, a.project}
	return chatResponse{event: chatNewMessageEvent, payload: payload}, nil
}

func (s *ChatService) edit(r *http.Request, tx *sql.Tx, a chatAccess, input chatInput) (chatResponse, error) {
	id := r.PathValue("messageID")
	var user sql.NullString
	err := tx.QueryRowContext(r.Context(), `
		SELECT user_id FROM syntrofic_tex.project_chat_messages
		 WHERE project_id = $1 AND id = $2 FOR UPDATE`, a.project, id).Scan(&user)
	if err != nil {
		return chatResponse{}, missingErr(err)
	}
	if !user.Valid || user.String != a.user {
		return chatResponse{}, projects.ErrForbidden
	}
	_, err = tx.ExecContext(r.Context(), `
		UPDATE syntrofic_tex.project_chat_messages
		SET content = $3, edited_at = greatest(sent_at, (extract(epoch FROM clock_timestamp()) * 1000)::bigint)
		WHERE project_id = $1 AND id = $2`, a.project, id, input.Content)
	if err != nil {
		return chatResponse{}, err
	}
	return chatResponse{event: chatEditMessageEvent, payload: map[string]string{
		"messageId": id, "userId": a.user, "content": input.Content,
	}}, nil
}

func (s *ChatService) delete(r *http.Request, tx *sql.Tx, a chatAccess, _ chatInput) (chatResponse, error) {
	id := r.PathValue("messageID")
	var user sql.NullString
	err := tx.QueryRowContext(r.Context(), `
		SELECT user_id FROM syntrofic_tex.project_chat_messages
		 WHERE project_id = $1 AND id = $2 FOR UPDATE`, a.project, id).Scan(&user)
	if err != nil {
		return chatResponse{}, missingErr(err)
	}
	if a.role != "owner" && (!user.Valid || user.String != a.user) {
		return chatResponse{}, projects.ErrForbidden
	}
	_, err = tx.ExecContext(r.Context(), `
		DELETE FROM syntrofic_tex.project_chat_messages
		 WHERE project_id = $1 AND id = $2`, a.project, id)
	if err != nil {
		return chatResponse{}, err
	}
	return chatResponse{event: chatDeleteMessageEvent, payload: map[string]string{"messageId": id, "userId": a.user}}, nil
}

func validChatContent(content string) bool {
	return content != "" && !strings.ContainsRune(content, 0) && len(utf16.Encode([]rune(content))) <= 10*1024
}

func writeChatError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, projects.ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, projects.ErrForbidden):
		http.Error(w, "chat access is forbidden", http.StatusForbidden)
	case errors.Is(err, projects.ErrInvalid):
		http.Error(w, "invalid chat request", http.StatusBadRequest)
	case errors.Is(err, errChatRateLimit):
		http.Error(w, "Rate limit reached, please try again later", http.StatusTooManyRequests)
	default:
		http.Error(w, "project chat is unavailable", http.StatusServiceUnavailable)
	}
}
