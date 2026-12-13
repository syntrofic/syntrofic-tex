package gitaccess

import (
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /oauth/personal-access-tokens", s.account(s.listHTTP))
	mux.HandleFunc("POST /oauth/personal-access-tokens", s.account(s.createHTTP))
	mux.HandleFunc("DELETE /oauth/personal-access-tokens/{tokenID}", s.account(s.revokeHTTP))
	mux.HandleFunc("GET /oauth/token/info", s.infoHTTP)
}

func (s *Service) account(handle func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, ok := auth.UserID(r.Context())
		if !ok {
			respond(w, http.StatusUnauthorized, map[string]string{"message": "Unauthorized"})
			return
		}
		handle(w, r, userID)
	}
}

func (s *Service) listHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	tokens, err := s.list(r.Context(), userID)
	if err != nil {
		respondError(w, err)
		return
	}
	respond(w, http.StatusOK, tokens)
}

func (s *Service) createHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	secret, err := s.create(r.Context(), userID)
	if err != nil {
		respondError(w, err)
		return
	}
	actor, _ := auth.CurrentUser(r.Context())
	_ = postgres.RecordAudit(r.Context(), s.db, "user", userID, "create-git-token", userID, actor.Email, auth.ClientIP(r), nil)
	respond(w, http.StatusOK, map[string]string{"accessToken": secret})
}

func (s *Service) revokeHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	id := r.PathValue("tokenID")
	if err := s.revoke(r.Context(), userID, id); err != nil {
		respondError(w, err)
		return
	}
	actor, _ := auth.CurrentUser(r.Context())
	_ = postgres.RecordAudit(r.Context(), s.db, "user", userID, "delete-git-token", userID, actor.Email, auth.ClientIP(r), map[string]string{"tokenId": id})
	respond(w, http.StatusOK, map[string]string{"message": "Token deleted"})
}

func (s *Service) infoHTTP(w http.ResponseWriter, r *http.Request) {
	authorization := r.Header.Values("Authorization")
	token := ""
	if len(authorization) == 1 {
		scheme, value, ok := strings.Cut(authorization[0], " ")
		if ok && strings.EqualFold(scheme, "Bearer") {
			token = value
		}
	}
	_, expires, err := s.check(r.Context(), token)
	if errors.Is(err, ErrUnauthorized) {
		w.Header().Set("WWW-Authenticate", `Bearer realm="Syntrofic TeX Git"`)
		respond(w, http.StatusUnauthorized, map[string]string{
			"error": "Unauthorized", "error_description": "Unauthorized request: invalid token",
		})
		return
	}
	if err != nil {
		respondError(w, err)
		return
	}
	respond(w, http.StatusOK, struct {
		Scope     string    `json:"scope"`
		ExpiresAt time.Time `json:"accessTokenExpiresAt"`
	}{scope, expires})
}

func respondError(w http.ResponseWriter, err error) {
	status, message := http.StatusServiceUnavailable, "Git access tokens are unavailable"
	switch {
	case errors.Is(err, ErrUnauthorized):
		status, message = http.StatusUnauthorized, "Unauthorized"
	case errors.Is(err, errDisabled):
		status, message = http.StatusForbidden, errDisabled.Error()
	case errors.Is(err, errTokenLimit):
		status, message = http.StatusBadRequest, errTokenLimit.Error()
	case errors.Is(err, errNotFound):
		status, message = http.StatusNotFound, errNotFound.Error()
	default:
		slog.Error("git access token request failed", "error", err)
	}
	respond(w, status, map[string]string{"message": message})
}

func respond(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
