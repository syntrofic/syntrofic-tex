package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /workbench/access", s.accessHTTP)
	mux.HandleFunc("POST /workbench/chat", s.chatHTTP)
}

func (s *Service) accessHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	user, ok := auth.UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "login_required")
		return
	}
	access, err := s.Access(r.Context(), user)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "internal")
		return
	}
	writeJSON(w, http.StatusOK, access)
}

type chatRequest struct {
	Messages     []uiMessage     `json:"messages"`
	Summary      json.RawMessage `json:"summary"`
	EnabledTools []string        `json:"enabledTools"`
}

func (s *Service) chatHTTP(w http.ResponseWriter, r *http.Request) {
	user, ok := auth.UserID(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "login_required")
		return
	}
	access, err := s.Access(r.Context(), user)
	if err != nil {
		writeError(w, http.StatusServiceUnavailable, "internal")
		return
	}
	if !access.Allowed {
		writeError(w, http.StatusForbidden, "ai_access_denied")
		return
	}
	if !s.Configured() {
		writeError(w, http.StatusForbidden, "ai_not_configured")
		return
	}
	var request chatRequest
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 12<<20))
	if err := decoder.Decode(&request); err != nil || decoder.Decode(new(any)) != io.EOF || request.Messages == nil {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	var summary string
	if len(request.Summary) > 0 && (request.Summary[0] != '"' || json.Unmarshal(request.Summary, &summary) != nil) {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if err := validateMessages(request.Messages); err != nil {
		if errors.Is(err, errAttachment) {
			writeError(w, http.StatusBadRequest, "invalid_attachments")
		} else {
			writeError(w, http.StatusBadRequest, "invalid_messages")
		}
		return
	}
	budget := s.config.MaxSteps - toolCount(request.Messages)
	if budget <= 0 {
		writeError(w, http.StatusConflict, "ai_tool_call_limit_exceeded")
		return
	}
	remaining, reset, limited, err := s.Remaining(r.Context(), user)
	if err == nil && limited && remaining == 0 {
		actor, _ := auth.CurrentUser(r.Context())
		_ = postgres.RecordAudit(r.Context(), s.db, "user", user, "ai-quota-breach", user, actor.Email, auth.ClientIP(r), map[string]string{"tool": "workbench"})
		quotaHeaders(w, 0, reset)
		w.Header().Set("RateLimit-Reset", strconv.Itoa(reset))
		writeError(w, http.StatusTooManyRequests, "ai_token_quota_exceeded")
		return
	}
	if err != nil || !limited {
		remaining, reset = 100000000, 0
	}
	tools, serverTools, system := s.configuredTools(request.EnabledTools)
	history := condenseOutputs(request.Messages)
	modelInput, err := modelMessages(history, knownTools(tools))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_messages")
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), maxProviderRun)
	defer cancel()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Vercel-AI-UI-Message-Stream", "v1")
	w.Header().Set("RateLimit-Remaining", "1000000")
	w.Header().Set("RateLimit-Reset", "0")
	quotaHeaders(w, remaining, reset)
	controller := http.NewResponseController(w)
	_ = controller.SetWriteDeadline(time.Now().Add(maxProviderRun + 10*time.Second))
	send := &uiStream{w: w, controller: controller, user: user, service: s, budget: budget}
	messageID := newID()
	last := history[len(history)-1]
	if last.Role == "assistant" && last.ID != "" {
		messageID = last.ID
	}
	if err := send.event("start", wireObject{"messageId": messageID}); err != nil {
		return
	}
	if compact := s.compactHistory(ctx, user, history, summary); compact != nil {
		if recent, err := modelMessages(compact.messages, knownTools(tools)); err == nil {
			modelInput, history, summary = recent, compact.messages, compact.summary
			if err := send.event("data-compaction", wireObject{
				"data": wireObject{"summary": summary, "upToMessageId": compact.upTo}, "transient": true,
			}); err != nil {
				return
			}
		}
	}
	if summary != "" {
		system += "\n\nThe earlier part of this conversation was summarized:\n\n" + summary
	}
	model, pdf := s.chooseModel(history)
	finish, err := s.runChat(ctx, send, model, system, modelInput, tools, serverTools)
	if err != nil {
		if ctx.Err() != nil && r.Context().Err() != nil {
			return
		}
		message := "The AI service returned an error. Please try again."
		var upstream gatewayError
		if pdf && errors.As(err, &upstream) && (upstream.status == 400 || upstream.status == 415 || upstream.status == 422) {
			message = "ai_pdf_not_supported"
		}
		if send.event("error", wireObject{"errorText": message}) != nil {
			return
		}
		finish = "error"
	}
	if send.event("finish", wireObject{"finishReason": finish}) == nil {
		_ = send.data([]byte("[DONE]"))
	}
}

func quotaHeaders(w http.ResponseWriter, remaining int64, reset int) {
	w.Header().Set("Token-RateLimit-Remaining", strconv.FormatInt(remaining, 10))
	w.Header().Set("Token-RateLimit-Reset", strconv.Itoa(reset))
}

func writeError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, status, wireObject{"error": message})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
