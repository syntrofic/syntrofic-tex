package webpages

import (
	"errors"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

type invitationPageData struct {
	pageData
	ProjectID   string
	ProjectName string
	Token       string
}

type tokenPageData struct {
	pageData
	PostURL string
}

// RegisterInvitations serves the upstream invitation and expired-link shells.
// Accepting an invitation always goes through the project membership service.
func (s *Service) RegisterInvitations(mux *http.ServeMux, projectService *projects.Service) error {
	invitation, err := loadTemplate(s.artifacts, "project-invite.gohtml", invitationPageData{})
	if err != nil {
		return err
	}
	invalid, err := loadTemplate(s.artifacts, "project-invite-not-valid.gohtml", pageData{})
	if err != nil {
		return err
	}
	legacy, err := loadTemplate(s.artifacts, "token-access.gohtml", tokenPageData{})
	if err != nil {
		return err
	}
	publicInvite, err := loadTemplate(s.artifacts, "project-invite-guest.gohtml", invitationPageData{})
	if err != nil {
		return err
	}
	publicLegacy, err := loadTemplate(s.artifacts, "token-access-guest.gohtml", tokenPageData{})
	if err != nil {
		return err
	}
	mux.HandleFunc("GET /project-sharing-login.js", serveSharingLoginScript)
	mux.HandleFunc("GET /project/{projectID}/invite/token/{token}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		page, ok := s.sessionPage(w, r)
		if !ok {
			return
		}
		projectID, token := r.PathValue("projectID"), r.PathValue("token")
		preview, err := projectService.PreviewInvitation(r.Context(), page.User.ID, projectID, token)
		switch {
		case errors.Is(err, projects.ErrNotFound):
			renderPageResponse(w, invalid, page, page, false, http.StatusNotFound)
		case err != nil:
			http.Error(w, "Project invitation is unavailable", http.StatusServiceUnavailable)
		case preview.Member:
			http.Redirect(w, r, "/project/"+projectID, http.StatusSeeOther)
		default:
			renderPage(w, invitation, page, invitationPageData{page, projectID, preview.ProjectName, token}, false)
		}
	})
	mux.HandleFunc("GET /project/{projectID}/share", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Referrer-Policy", "no-referrer")
		if !projectService.SharesEnabled() {
			http.NotFound(w, r)
			return
		}
		projectID := r.PathValue("projectID")
		if _, ok := s.user(r); !ok {
			enabled, err := projectService.HasPublicSharingLink(r.Context(), projectID)
			if err != nil {
				http.Error(w, "Project sharing is unavailable", http.StatusServiceUnavailable)
			} else if enabled {
				page := s.publicPage(r)
				renderPage(w, publicInvite, page, invitationPageData{pageData: page, ProjectID: projectID}, false)
			} else {
				serveSharingLogin(w)
			}
			return
		}
		page, ok := s.sessionPage(w, r)
		if ok {
			renderPage(w, invitation, page, invitationPageData{pageData: page, ProjectID: projectID}, false)
		}
	})
	for _, readOnly := range []bool{false, true} {
		path := "GET /{legacyToken}"
		if readOnly {
			path = "GET /read/{legacyToken}"
		}
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) {
			if !projectService.SharesEnabled() || !projects.ValidLegacyShareToken(r.PathValue("legacyToken"), readOnly) {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Referrer-Policy", "no-referrer")
			if _, ok := s.user(r); !ok {
				page := s.publicPage(r)
				renderPage(w, publicLegacy, page, tokenPageData{page, r.URL.Path + "/grant"}, false)
				return
			}
			page, ok := s.sessionPage(w, r)
			if ok {
				renderPage(w, legacy, page, tokenPageData{page, r.URL.Path + "/grant"}, false)
			}
		})
	}
	return nil
}

// A fragment is only visible in the browser. Carry it through Casdoor's
// server-side return path before leaving the site.
func serveSharingLogin(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; frame-ancestors 'none'; base-uri 'none'")
	_, _ = w.Write([]byte(`<!doctype html><html lang="en"><meta charset="utf-8"><title>Sign in or Sign up</title><main><p>Sign in to open the project invitation.</p><a id="sign-in" href="/login">Sign in or Sign up</a></main><script defer src="/project-sharing-login.js"></script></html>`))
}

func serveSharingLoginScript(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = w.Write([]byte(`const fragment = /^#[A-Za-z0-9_-]{43}$/.test(location.hash) ? location.hash : '';
const redirect = '/login?' + new URLSearchParams({redir: location.pathname + fragment});
document.getElementById('sign-in').href = redirect;
location.replace(redirect);`))
}
