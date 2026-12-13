package projects

import (
	"errors"
	"net/http"
	"net/url"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
)

func (s *Service) registerGuestLinkRoutes(mux *http.ServeMux, userID func(*http.Request) (string, bool)) {
	register := func(pattern string, account endpoint, guest http.HandlerFunc) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("Cache-Control", "private, no-store")
			if id, ok := userID(r); ok && invalidOwner(id) == nil {
				if err := account(w, r, id); err != nil {
					writeError(w, r, err)
				}
				return
			}
			guest(w, r)
		})
	}
	register("POST /project/{projectID}/share/validate", s.validateLinkHTTP, s.validateGuestLinkHTTP)
	register("POST /read/{legacyToken}/grant", s.grantLegacyHTTP(true), s.grantLegacyGuestHTTP(true))
	register("POST /{legacyToken}/grant", s.grantLegacyHTTP(false), s.grantLegacyGuestHTTP(false))
	for _, prefix := range []string{"/project", "/Project"} {
		mux.HandleFunc("GET "+prefix+"/{projectID}/sharing-updates", s.sharingUpdatesPageHTTP)
		mux.HandleFunc("POST "+prefix+"/{projectID}/sharing-updates/join", s.sharingUpdatesActionHTTP)
		mux.HandleFunc("POST "+prefix+"/{projectID}/sharing-updates/view", s.sharingUpdatesActionHTTP)
	}
}

func (s *Service) sharingUpdatesPageHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-store")
	projectID := r.PathValue("projectID")
	principal, ok := auth.ProjectUserID(r.Context(), projectID)
	if !ok || invalidOwner(principal) != nil {
		http.Redirect(w, r, "/login", http.StatusFound)
		return
	}
	if _, err := s.OpenProject(r.Context(), principal, projectID); err != nil {
		writeError(w, r, err)
		return
	}
	http.Redirect(w, r, "/project/"+url.PathEscape(projectID), http.StatusFound)
}

func (s *Service) sharingUpdatesActionHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "private, no-store")
	projectID := r.PathValue("projectID")
	principal, ok := auth.ProjectUserID(r.Context(), projectID)
	if !ok || invalidOwner(principal) != nil {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
		return
	}
	if _, err := s.OpenProject(r.Context(), principal, projectID); err != nil {
		writeError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Service) validateGuestLinkHTTP(w http.ResponseWriter, r *http.Request) {
	var input tokenInput
	if err := readJSON(w, r, &input); err != nil {
		writeError(w, r, err)
		return
	}
	err := s.grantModernGuest(w, r, r.PathValue("projectID"), input.Token)
	if err != nil && !errors.Is(err, ErrNotFound) {
		writeError(w, r, err)
		return
	}
	_ = writeJSON(w, linkValidation{Valid: err == nil, Redirect: err == nil})
}

func (s *Service) grantLegacyGuestHTTP(readOnly bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var input legacyGrantInput
		if err := readJSON(w, r, &input); err != nil {
			writeError(w, r, err)
			return
		}
		token := r.PathValue("legacyToken")
		if !s.SharesEnabled() || !ValidLegacyShareToken(token, readOnly) {
			writeError(w, r, ErrNotFound)
			return
		}
		if !readOnly && !s.sharing.guest.edit {
			login := "/login?" + url.Values{"redir": {"/" + token}}.Encode()
			_ = writeJSON(w, legacyGrant{Redirect: login, AnonWriteAccessDenied: true})
			return
		}
		response, err := s.grantLegacyGuest(w, r, token, readOnly)
		if err != nil {
			writeError(w, r, err)
			return
		}
		_ = writeJSON(w, response)
	}
}
