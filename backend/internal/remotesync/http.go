package remotesync

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func providerFeatureEnabled(eff accountfeatures.Effective, name string) bool {
	switch name {
	case GitHub:
		return eff.GitHub
	case GitLab:
		return eff.GitLab
	case Gitea:
		return eff.Gitea
	default:
		return false
	}
}

func (s *Service) requireProviderUser(ctx context.Context, providerName, user string) error {
	eff, err := accountfeatures.ForUser(ctx, s.db, user, accountfeatures.DefaultCompileTimeout)
	if err != nil {
		return err
	}
	if !providerFeatureEnabled(eff, providerName) {
		return gitbridge.ErrForbidden
	}
	return nil
}

func (s *Service) requireProviderProject(ctx context.Context, providerName, projectID, user string) error {
	if err := s.requireProviderUser(ctx, providerName, user); err != nil {
		return err
	}
	eff, err := accountfeatures.ForProject(ctx, s.db, projectID, accountfeatures.DefaultCompileTimeout)
	if err != nil {
		return err
	}
	if !providerFeatureEnabled(eff, providerName) {
		return gitbridge.ErrForbidden
	}
	return nil
}

type route func(http.ResponseWriter, *http.Request, string)

func authRoute(fn route) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		user, ok := auth.UserID(r.Context())
		if !ok {
			respondError(w, errUnauthenticated, "")
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Minute)
		defer cancel()
		fn(w, r.WithContext(ctx), user)
	}
}

func (s *Service) Register(mux *http.ServeMux) {
	registerUnlinkRoutes(mux, s.db, s.projects)
	for _, name := range []string{GitHub, GitLab, Gitea} {
		account := "/user/" + name + "-sync/"
		project := "/project/{projectID}/" + name + "-sync"
		if p := s.providers[name]; p != nil {
			s.registerActive(mux, p, account, project)
		}
	}
}

// RegisterUnlinkOnly mounts account and project unlink endpoints when all remote Git providers are disabled.
func RegisterUnlinkOnly(mux *http.ServeMux, db *sql.DB, projects ProjectBackend) {
	registerUnlinkRoutes(mux, db, projects)
}

func registerUnlinkRoutes(mux *http.ServeMux, db *sql.DB, projects ProjectBackend) {
	for _, name := range []string{GitHub, GitLab, Gitea} {
		providerName := name
		account := "/user/" + providerName + "-sync/"
		project := "/project/{projectID}/" + providerName + "-sync"
		mux.HandleFunc("POST "+account+"unlink", authRoute(func(w http.ResponseWriter, r *http.Request, user string) {
			if _, err := db.ExecContext(r.Context(), `DELETE FROM syntrofic_tex.remote_git_credentials WHERE provider=$1 AND user_id=$2`, providerName, user); err != nil {
				respondError(w, err, "")
				return
			}
			actor, _ := auth.CurrentUser(r.Context())
			_ = postgres.RecordAudit(r.Context(), db, "user", user, "unlink-"+providerName, user, actor.Email, auth.ClientIP(r), nil)
			w.WriteHeader(http.StatusOK)
		}))
		mux.HandleFunc("DELETE "+project, authRoute(func(w http.ResponseWriter, r *http.Request, user string) {
			id := r.PathValue("projectID")
			if !kernel.ValidObjectID(id) {
				respondError(w, gitbridge.ErrNotFound, "")
				return
			}
			owner, email, err := projects.RemoteSyncOwner(r.Context(), id, user)
			if err != nil {
				respondError(w, err, "")
				return
			}
			if !owner {
				respond(w, http.StatusForbidden, map[string]string{"ownerEmail": email})
				return
			}
			unlock, err := lockProject(r.Context(), db, providerName, id)
			if err != nil {
				respondError(w, err, "")
				return
			}
			defer unlock()
			_, err = db.ExecContext(r.Context(), `DELETE FROM syntrofic_tex.remote_git_projects WHERE provider=$1 AND project_id=$2`, providerName, id)
			if err != nil {
				respondError(w, err, "")
				return
			}
			actor, _ := auth.CurrentUser(r.Context())
			_ = postgres.RecordAudit(r.Context(), db, "project", id, "integration-repo-unlinked", user, actor.Email, auth.ClientIP(r), map[string]string{"provider": providerName})
			w.WriteHeader(http.StatusOK)
		}))
	}
}

func (s *Service) registerActive(mux *http.ServeMux, p *provider, account, project string) {
	userAllowed := func(fn route) http.HandlerFunc {
		return authRoute(func(w http.ResponseWriter, r *http.Request, user string) {
			if err := s.requireProviderUser(r.Context(), p.name, user); err != nil {
				respondError(w, err, "")
				return
			}
			fn(w, r, user)
		})
	}
	projectAllowed := func(fn func(http.ResponseWriter, *http.Request, string, string)) http.HandlerFunc {
		return authRoute(projectRoute(func(w http.ResponseWriter, r *http.Request, id, user string) {
			if err := s.requireProviderProject(r.Context(), p.name, id, user); err != nil {
				respondError(w, err, "")
				return
			}
			fn(w, r, id, user)
		}))
	}
	mux.HandleFunc("GET "+account+"oauth2", userAllowed(func(w http.ResponseWriter, r *http.Request, user string) {
		location, err := s.startOAuth(r.Context(), p, user, auth.CSRFToken(r.Context()))
		if err != nil {
			respondError(w, err, "")
			return
		}
		http.Redirect(w, r, location, http.StatusFound)
	}))
	mux.HandleFunc("GET "+account+"oauth2/callback", userAllowed(func(w http.ResponseWriter, r *http.Request, user string) {
		q := r.URL.Query()
		err := s.completeOAuth(r.Context(), p, user, auth.CSRFToken(r.Context()), q.Get("state"), q.Get("code"))
		if err != nil {
			respondError(w, err, "")
			return
		}
		actor, _ := auth.CurrentUser(r.Context())
		_ = postgres.RecordAudit(r.Context(), s.db, "user", user, "link-"+p.name, user, actor.Email, auth.ClientIP(r), nil)
		http.Redirect(w, r, "/user/settings?oauth-complete="+p.name+"#project-sync", http.StatusFound)
	}))
	mux.HandleFunc("GET "+account+"status", authRoute(func(w http.ResponseWriter, r *http.Request, user string) {
		if err := s.requireProviderUser(r.Context(), p.name, user); err != nil {
			if errors.Is(err, gitbridge.ErrForbidden) {
				respond(w, http.StatusOK, false)
				return
			}
			respondError(w, err, "")
			return
		}
		creds, err := s.credentials(r.Context(), p, user)
		if err == nil {
			_, err = s.getIdentity(r.Context(), p, creds.Token.AccessToken)
		}
		if err != nil && !errors.Is(err, errUnauthenticated) {
			respondError(w, err, "")
			return
		}
		respond(w, http.StatusOK, err == nil)
	}))
	mux.HandleFunc("GET "+account+"orgs", userAllowed(func(w http.ResponseWriter, r *http.Request, user string) {
		creds, err := s.credentials(r.Context(), p, user)
		if err != nil {
			respondError(w, err, "")
			return
		}
		orgs, err := s.orgs(r.Context(), p, creds.Token.AccessToken)
		respondResult(w, orgs, err)
	}))
	mux.HandleFunc("GET "+account+"repos", userAllowed(func(w http.ResponseWriter, r *http.Request, user string) {
		creds, err := s.credentials(r.Context(), p, user)
		if errors.Is(err, errUnauthenticated) {
			respond(w, http.StatusOK, nil)
			return
		}
		if err != nil {
			respondError(w, err, "")
			return
		}
		repos, err := s.repos(r.Context(), p, creds.Token.AccessToken)
		if errors.Is(err, errUnauthenticated) {
			respond(w, http.StatusOK, nil)
			return
		}
		respondResult(w, map[string][]repository{"repos": repos}, err)
	}))
	mux.HandleFunc("POST /project/new/"+p.name+"-sync", userAllowed(func(w http.ResponseWriter, r *http.Request, user string) {
		var input importRequest
		if !decodeBody(w, r, &input) {
			return
		}
		id, err := s.importProject(r.Context(), p, user, input)
		respondResult(w, map[string]string{"projectId": id}, err)
	}))
	mux.HandleFunc("GET "+project+"/state", projectAllowed(func(w http.ResponseWriter, r *http.Request, id, user string) {
		state, err := s.projectState(r.Context(), p, id, user)
		respondResult(w, state, err)
	}))
	mux.HandleFunc("GET "+project+"/merge/overview", projectAllowed(func(w http.ResponseWriter, r *http.Request, id, user string) {
		view, err := s.overview(r.Context(), p, id, user)
		respondResult(w, view, err)
	}))
	mux.HandleFunc("POST "+project+"/merge", projectAllowed(func(w http.ResponseWriter, r *http.Request, id, user string) {
		var input struct {
			Message  string `json:"message"`
			Resolved bool   `json:"claimConflictIsResolved"`
		}
		if !decodeBody(w, r, &input) {
			return
		}
		state, err := s.merge(r.Context(), p, id, user, input.Message, input.Resolved)
		respondResult(w, state, err)
	}))
	mux.HandleFunc("POST "+project+"/export", projectAllowed(func(w http.ResponseWriter, r *http.Request, id, user string) {
		var input exportRequest
		if !decodeBody(w, r, &input) {
			return
		}
		if err := s.export(r.Context(), p, id, user, input); err != nil {
			respondError(w, err, "github_validation_check")
			return
		}
		actor, _ := auth.CurrentUser(r.Context())
		_ = postgres.RecordAudit(r.Context(), s.db, "project", id, "integration-repo-linked", user, actor.Email, auth.ClientIP(r), map[string]string{"provider": p.name})
		w.WriteHeader(http.StatusOK)
	}))
}

func projectRoute(fn func(http.ResponseWriter, *http.Request, string, string)) route {
	return func(w http.ResponseWriter, r *http.Request, user string) {
		id := r.PathValue("projectID")
		if !kernel.ValidObjectID(id) {
			respondError(w, gitbridge.ErrNotFound, "")
			return
		}
		fn(w, r, id, user)
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, target any) bool {
	if err := httpapp.ReadJSON(w, r, 1<<20, target); err != nil {
		respondError(w, gitbridge.ErrInvalid, "")
		return false
	}
	return true
}

func respondResult(w http.ResponseWriter, value any, err error) {
	if err != nil {
		respondError(w, err, "")
		return
	}
	respond(w, http.StatusOK, value)
}

func respond(w http.ResponseWriter, status int, value any) {
	_ = httpapp.WriteJSON(w, status, value)
}

func respondError(w http.ResponseWriter, err error, key string) {
	status, message := http.StatusInternalServerError, "Git synchronization failed"
	switch {
	case errors.Is(err, errUnauthenticated):
		status, message = http.StatusUnauthorized, errUnauthenticated.Error()
	case errors.Is(err, gitbridge.ErrForbidden):
		status, message = http.StatusForbidden, gitbridge.ErrForbidden.Error()
	case errors.Is(err, errNotLinked), errors.Is(err, errRemoteNotFound), errors.Is(err, gitbridge.ErrNotFound):
		status, message = http.StatusNotFound, "Git repository or project not found"
	case errors.Is(err, gitbridge.ErrConflict):
		status, message = http.StatusConflict, gitbridge.ErrConflict.Error()
	case errors.Is(err, gitbridge.ErrInvalid):
		status, message = http.StatusUnprocessableEntity, gitbridge.ErrInvalid.Error()
	case errors.Is(err, errRemoteUnavailable):
		status, message = http.StatusBadGateway, errRemoteUnavailable.Error()
	}
	result := map[string]string{"message": message}
	if key != "" {
		result["key"] = key
	}
	respond(w, status, result)
}
