package admin

import (
	"encoding/json"
	"io"
	"net/http"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
)

func (s *Service) Register(mux *http.ServeMux) {
	if s.config.SiteOperations != nil {
		s.registerSiteForms(mux)
	}
	mux.HandleFunc("GET /admin/users/list", s.api(false, s.usersHTTP))
	mux.HandleFunc("GET /admin/projects/list", s.api(false, s.projectsHTTP))
	mux.HandleFunc("GET /admin/user/{userId}/projects/list", s.api(false, s.userProjectsHTTP))
	mux.HandleFunc("GET /admin/user/{userId}/audit-log/list", s.api(false, s.userAuditHTTP))
	mux.HandleFunc("GET /admin/project/{projectId}/audit-log/list", s.api(false, s.projectAuditHTTP))
	mux.HandleFunc("DELETE /admin/project/{projectId}", s.api(true, s.deleteProjectHTTP))
	mux.HandleFunc("POST /admin/project/{projectId}/undelete", s.api(true, s.restoreProjectHTTP))
	if s.config.Projects != nil {
		mux.HandleFunc("DELETE /admin/project/{projectId}/purge", s.api(true, s.purgeProjectHTTP))
	}
	if s.config.History != nil && s.config.Projects != nil {
		mux.HandleFunc("POST /admin/project/{projectId}/doc/{docId}/restore", s.api(true, s.restoreDocumentHTTP))
	}
	mux.HandleFunc("GET /admin/user/{userId}/ai-usage", s.api(false, s.aiUsageHTTP))
	mux.HandleFunc("POST /admin/user/{userId}/ai-usage/reset", s.api(true, s.resetAIUsageHTTP))
	mux.HandleFunc("POST /admin/user/{userId}/update", s.api(true, s.updateUserHTTP))
	mux.HandleFunc("POST /admin/user/{userId}/clear-sessions", s.api(true, s.clearSessionsHTTP))
	if s.config.Gallery != nil {
		mux.HandleFunc("GET /admin/templates/list", s.api(false, s.templatesHTTP))
		mux.HandleFunc("DELETE /admin/templates/{templateId}", s.api(true, s.deleteTemplateHTTP))
	}
}

func (s *Service) usersHTTP(_ http.ResponseWriter, r *http.Request, _ auth.User) (any, error) {
	result, _, err := s.UsersPage(r.Context(), r.URL.Query())
	return result, err
}

func (s *Service) projectsHTTP(_ http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	return s.projectList(r.Context(), r.URL.Query(), "", actor.ID)
}

func (s *Service) userProjectsHTTP(_ http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	target := r.PathValue("userId")
	if err := s.queryUser(r.Context(), target); err != nil {
		return nil, err
	}
	return s.projectList(r.Context(), r.URL.Query(), target, actor.ID)
}

func (s *Service) userAuditHTTP(_ http.ResponseWriter, r *http.Request, _ auth.User) (any, error) {
	return s.auditList(r.Context(), r.URL.Query(), "user", r.PathValue("userId"))
}

func (s *Service) projectAuditHTTP(_ http.ResponseWriter, r *http.Request, _ auth.User) (any, error) {
	return s.auditList(r.Context(), r.URL.Query(), "project", r.PathValue("projectId"))
}

func (s *Service) aiUsageHTTP(_ http.ResponseWriter, r *http.Request, _ auth.User) (any, error) {
	return s.aiUsage(r.Context(), r.PathValue("userId"))
}

func (s *Service) resetAIUsageHTTP(_ http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	return s.resetAIUsage(r.Context(), actor, r.PathValue("userId"))
}

func (s *Service) updateUserHTTP(w http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	var body struct {
		AIFeatures struct {
			Enabled *bool `json:"enabled"`
		} `json:"aiFeatures"`
	}
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&body); err != nil || decoder.Decode(new(any)) != io.EOF || body.AIFeatures.Enabled == nil {
		return nil, errBadRequest
	}
	return s.updateAI(r.Context(), actor, r.PathValue("userId"), *body.AIFeatures.Enabled)
}

func (s *Service) clearSessionsHTTP(_ http.ResponseWriter, r *http.Request, actor auth.User) (any, error) {
	sessions, err := s.clearSessions(r.Context(), actor, r.PathValue("userId"))
	return map[string]any{"sessions": sessions}, err
}
