package chat

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func (s *Service) Register(router *http.ServeMux) {
	router.HandleFunc("GET /project/{projectID}/messages", s.handle(s.list))
	router.HandleFunc("POST /project/{projectID}/messages", s.handle(s.send))
	router.HandleFunc("POST /project/{projectID}/messages/{messageID}/edit", s.handle(s.edit))
	router.HandleFunc("DELETE /project/{projectID}/messages/{messageID}", s.handle(s.delete))
}

type chatResponse struct {
	messages []message
	event    string
	payload  any
}

type chatInput struct {
	Content  string  `json:"content"`
	ClientID *string `json:"client_id"`
}

type action func(*http.Request, *sql.Tx, access, chatInput) (chatResponse, error)

func (s *Service) handle(route action) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := auth.UserID(r.Context())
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
			if err := decodeChat(w, r, &input); err != nil || !validContent(input.Content) ||
				(!isNewMessage && input.ClientID != nil) {
				writeError(w, r, projects.ErrInvalid)
				return
			}
		}
		result, err := s.apply(r, access{project: project, user: user}, isNewMessage, input, route)
		if err != nil {
			writeError(w, r, err)
			return
		}
		if result.event == "" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(result.messages)
			return
		}
		s.publishMessage(r.Context(), project, result)
		w.WriteHeader(http.StatusNoContent)
	}
}

func (s *Service) apply(r *http.Request, a access, send bool, input chatInput, route action) (chatResponse, error) {
	return s.transaction(r.Context(), a, send, func(tx *sql.Tx, locked access) (chatResponse, error) {
		return route(r, tx, locked, input)
	})
}

func (s *Service) transaction(ctx context.Context, a access, send bool, run func(*sql.Tx, access) (chatResponse, error)) (chatResponse, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return chatResponse{}, err
	}
	defer tx.Rollback()
	role, err := lockAccess(ctx, tx, a, send)
	if err != nil {
		return chatResponse{}, err
	}
	a.role = role
	result, err := run(tx, a)
	if err != nil {
		return chatResponse{}, err
	}
	return result, tx.Commit()
}

func (s *Service) list(r *http.Request, tx *sql.Tx, a access, _ chatInput) (chatResponse, error) {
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
	messages, err := readMessages(r.Context(), tx, a.project, limit, before)
	return chatResponse{messages: messages}, err
}

func (s *Service) send(r *http.Request, tx *sql.Tx, a access, input chatInput) (chatResponse, error) {
	return sendMessage(r.Context(), tx, a, input)
}

func sendMessage(ctx context.Context, tx *sql.Tx, a access, input chatInput) (chatResponse, error) {
	created, err := createMessage(ctx, tx, a, input.Content)
	if err != nil {
		return chatResponse{}, err
	}
	payload := struct {
		message
		ClientID *string `json:"clientId,omitempty"`
		RoomID   string  `json:"room_id"`
	}{created, input.ClientID, a.project}
	return chatResponse{event: newMessageEvent, payload: payload}, nil
}

func (s *Service) edit(r *http.Request, tx *sql.Tx, a access, input chatInput) (chatResponse, error) {
	id := r.PathValue("messageID")
	if err := messageAuthor(r.Context(), tx, a, id); err != nil {
		return chatResponse{}, err
	}
	_, err := tx.ExecContext(r.Context(), `
		UPDATE syntrofic_tex.project_chat_messages
		SET content = $3, edited_at = greatest(sent_at, (extract(epoch FROM clock_timestamp()) * 1000)::bigint)
		WHERE project_id = $1 AND id = $2`, a.project, id, input.Content)
	if err != nil {
		return chatResponse{}, err
	}
	return chatResponse{event: editMessageEvent, payload: map[string]string{
		"messageId": id, "userId": a.user, "content": input.Content,
	}}, nil
}

func (s *Service) delete(r *http.Request, tx *sql.Tx, a access, _ chatInput) (chatResponse, error) {
	id := r.PathValue("messageID")
	if err := canDeleteMessage(r.Context(), tx, a, id); err != nil {
		return chatResponse{}, err
	}
	_, err := tx.ExecContext(r.Context(), `
		DELETE FROM syntrofic_tex.project_chat_messages
		WHERE project_id = $1 AND id = $2`, a.project, id)
	if err != nil {
		return chatResponse{}, err
	}
	return chatResponse{event: deleteMessageEvent, payload: map[string]string{"messageId": id, "userId": a.user}}, nil
}

func decodeChat(w http.ResponseWriter, r *http.Request, data any) error {
	r.Body = http.MaxBytesReader(w, r.Body, 96<<10)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(data); err != nil || decoder.Decode(new(any)) != io.EOF {
		return projects.ErrInvalid
	}
	return nil
}

func validContent(content string) bool {
	return content != "" && !strings.ContainsRune(content, 0) && len(utf16.Encode([]rune(content))) <= 10*1024
}

func writeError(w http.ResponseWriter, r *http.Request, err error) {
	switch {
	case errors.Is(err, projects.ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, projects.ErrForbidden):
		http.Error(w, "chat access is forbidden", http.StatusForbidden)
	case errors.Is(err, projects.ErrInvalid):
		http.Error(w, "invalid chat request", http.StatusBadRequest)
	case errors.Is(err, errRateLimit):
		http.Error(w, "Rate limit reached, please try again later", http.StatusTooManyRequests)
	default:
		http.Error(w, "project chat is unavailable", http.StatusServiceUnavailable)
	}
}
