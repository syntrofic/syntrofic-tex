package references

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
	"github.com/syntrofic/syntrofic-tex/backend/internal/remotefiles"
)

func providerFeatureAllowed(eff accountfeatures.Effective, name string) bool {
	switch name {
	case Zotero:
		return eff.Zotero
	case Mendeley:
		return eff.Mendeley
	default:
		return true
	}
}

func (s *Service) requireProviderUser(ctx context.Context, name, user string) error {
	if name != Zotero && name != Mendeley {
		return nil
	}
	eff, err := accountfeatures.ForUser(ctx, s.db, user, accountfeatures.DefaultCompileTimeout)
	if err != nil {
		return err
	}
	if !providerFeatureAllowed(eff, name) {
		return projects.ErrForbidden
	}
	return nil
}

func (s *Service) requireProviderProject(ctx context.Context, name, projectID, user string) error {
	if name != Zotero && name != Mendeley {
		return nil
	}
	if err := s.requireProviderUser(ctx, name, user); err != nil {
		return err
	}
	eff, err := accountfeatures.ForProject(ctx, s.db, projectID, accountfeatures.DefaultCompileTimeout)
	if err != nil {
		return err
	}
	if !providerFeatureAllowed(eff, name) {
		return projects.ErrForbidden
	}
	return nil
}

var projectID = regexp.MustCompile(`^[a-f0-9]{24}$`)

func (s *Service) Register(mux *http.ServeMux) {
	for _, name := range []string{Zotero, Mendeley} {
		mux.HandleFunc("POST /"+name+"/unlink", authenticated(func(w http.ResponseWriter, r *http.Request, user string) {
			if err := s.disconnect(r.Context(), name, user); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			actor, _ := auth.CurrentUser(r.Context())
			_ = postgres.RecordAudit(r.Context(), s.db, "user", user, "unlink-"+name, user, actor.Email, auth.ClientIP(r), nil)
			w.WriteHeader(http.StatusOK)
		}))
		if !s.Enabled(name) {
			continue
		}
		mux.HandleFunc("GET /user/"+name+"/oauth", authenticated(func(w http.ResponseWriter, r *http.Request, user string) {
			s.startHTTP(w, r, name, user)
		}))
		mux.HandleFunc("GET /user/"+name+"/oauth/callback", authenticated(func(w http.ResponseWriter, r *http.Request, user string) {
			s.completeHTTP(w, r, name, user)
		}))
		mux.HandleFunc("GET /"+name+"/groups", authenticated(func(w http.ResponseWriter, r *http.Request, user string) {
			s.groupsHTTP(w, r, name, user)
		}))
	}
	mux.HandleFunc("POST /project/{projectID}/linked_file", authenticated(s.createHTTP))
	mux.HandleFunc("POST /project/{projectID}/linked_file/{fileID}/refresh", authenticated(s.refreshHTTP))
	mux.HandleFunc("POST /project/{projectID}/references/indexAll", s.indexHTTP)
}

func authenticated(fn func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		user, ok := auth.UserID(r.Context())
		if !ok {
			http.Error(w, "Login required", http.StatusUnauthorized)
			return
		}
		fn(w, r, user)
	}
}

func resolveOAuth(w http.ResponseWriter, r *http.Request, name string, success bool) {
	message := "oauth-error"
	if success {
		message = "oauth-complete"
	}
	http.Redirect(w, r, "/user/settings?"+message+"="+name+"#references", http.StatusFound)
}

func (s *Service) startHTTP(w http.ResponseWriter, r *http.Request, name, user string) {
	if err := s.requireProviderUser(r.Context(), name, user); err != nil {
		resolveOAuth(w, r, name, false)
		return
	}
	session := auth.CSRFToken(r.Context())
	if session == "" {
		resolveOAuth(w, r, name, false)
		return
	}
	state, secret, redirect, err := s.providers[name].start(r.Context())
	if err == nil {
		err = s.pending(r.Context(), name, user, session, state, secret)
	}
	if err != nil {
		resolveOAuth(w, r, name, false)
		return
	}
	http.Redirect(w, r, redirect, http.StatusFound)
}

func (s *Service) completeHTTP(w http.ResponseWriter, r *http.Request, name, user string) {
	if err := s.requireProviderUser(r.Context(), name, user); err != nil {
		resolveOAuth(w, r, name, false)
		return
	}
	values, err := url.ParseQuery(r.URL.RawQuery)
	stateParam, verifierParam := "state", "code"
	if name == Zotero {
		stateParam, verifierParam = "oauth_token", "oauth_verifier"
	}
	session := auth.CSRFToken(r.Context())
	state, verifier := values.Get(stateParam), values.Get(verifierParam)
	if err != nil || session == "" || len(values[stateParam]) != 1 || len(values[verifierParam]) != 1 ||
		state == "" || len(state) > 4096 || verifier == "" || len(verifier) > 8192 {
		resolveOAuth(w, r, name, false)
		return
	}
	secret, err := s.consume(r.Context(), name, user, session, state)
	if err == nil {
		var credentials account
		credentials, err = s.providers[name].complete(r.Context(), state, secret, verifier)
		if err == nil {
			err = s.connect(r.Context(), name, user, credentials)
			if err == nil {
				actor, _ := auth.CurrentUser(r.Context())
				_ = postgres.RecordAudit(r.Context(), s.db, "user", user, "link-"+name, user, actor.Email, auth.ClientIP(r), nil)
			}
		}
	}
	resolveOAuth(w, r, name, err == nil)
}

func (s *Service) groupsHTTP(w http.ResponseWriter, r *http.Request, name, user string) {
	ctx, cancel := context.WithTimeout(r.Context(), 40*time.Second)
	defer cancel()
	if err := s.requireProviderUser(ctx, name, user); err != nil {
		if errors.Is(err, projects.ErrForbidden) {
			responseJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden", "message": name + "_groups_relink"})
			return
		}
		responseJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal", "message": name + "_groups_loading_error"})
		return
	}
	credentials, err := s.account(ctx, name, user)
	if err == nil {
		var groups []group
		groups, err = s.providers[name].groups(ctx, credentials)
		if err == nil {
			responseJSON(w, http.StatusOK, map[string][]group{"groups": groups})
			return
		}
	}
	if errors.Is(err, errReconnect) {
		responseJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden", "message": name + "_groups_relink"})
		return
	}
	responseJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal", "message": name + "_groups_loading_error"})
}

type importRequest struct {
	Name     string `json:"name"`
	ParentID string `json:"parent_folder_id"`
	Provider string `json:"provider"`
	Data     *struct {
		GroupID       string `json:"group_id"`
		Format        string `json:"format"`
		URL           string `json:"url"`
		SourceProject string `json:"source_project_id"`
		SourceEntity  string `json:"source_entity_path"`
		SourceOutput  string `json:"source_output_file_path"`
		BuildID       string `json:"build_id"`
		CLSIServerID  string `json:"clsiServerId"`
	} `json:"data"`
}

func (s *Service) createHTTP(w http.ResponseWriter, r *http.Request, user string) {
	var input importRequest
	if err := decodeJSON(w, r, &input); err != nil || input.Data == nil || !projectID.MatchString(input.ParentID) {
		writeLinkedError(w, projects.ErrInvalid)
		return
	}
	if !s.LinkedFileEnabled(input.Provider) && (!s.Enabled(input.Provider) || !validSource(input.Provider, input.Data.GroupID, input.Data.Format)) {
		writeLinkedError(w, projects.ErrInvalid)
		return
	}
	project := r.PathValue("projectID")
	if err := s.projects.CheckLinkedFileAccess(r.Context(), user, project); err != nil {
		writeLinkedError(w, err)
		return
	}
	source := projects.LinkedReference{Provider: input.Provider}
	switch input.Provider {
	case LinkedURL:
		source.URL = input.Data.URL
	case LinkedProjectFile:
		source.SourceProject, source.SourceEntity = input.Data.SourceProject, input.Data.SourceEntity
	case LinkedProjectOutput:
		source.SourceProject, source.SourceOutput, source.BuildID = input.Data.SourceProject, input.Data.SourceOutput, input.Data.BuildID
	default:
		source.GroupID, source.Format = input.Data.GroupID, input.Data.Format
	}
	file, err := s.importFile(r.Context(), user, project, input.ParentID, input.Name, "", source)
	if err != nil {
		writeLinkedError(w, err)
		return
	}
	responseJSON(w, http.StatusOK, map[string]string{"new_file_id": file.ID})
}

func (s *Service) refreshHTTP(w http.ResponseWriter, r *http.Request, user string) {
	var input struct {
		ClientID string `json:"clientId"`
		Reindex  bool   `json:"shouldReindexReferences"`
	}
	if err := decodeJSON(w, r, &input); err != nil || len(input.ClientID) > 128 {
		writeLinkedError(w, projects.ErrInvalid)
		return
	}
	project, fileID := r.PathValue("projectID"), r.PathValue("fileID")
	source, err := s.projects.LinkedReference(r.Context(), user, project, fileID)
	if err != nil {
		writeLinkedError(w, err)
		return
	}
	if !s.Enabled(source.Provider) && !s.LinkedFileEnabled(source.Provider) {
		writeLinkedError(w, projects.ErrInvalid)
		return
	}
	file, err := s.importFile(r.Context(), user, project, "", "", fileID, source)
	if err != nil {
		writeLinkedError(w, err)
		return
	}
	if input.Reindex {
		s.projects.ReindexLinkedReferences(r.Context(), project, input.ClientID)
	}
	responseJSON(w, http.StatusOK, map[string]string{"new_file_id": file.ID})
}

// The original editor indexes bibliography keys locally and uses this route
// to ask other connected editors to refresh their own index.
func (s *Service) indexHTTP(w http.ResponseWriter, r *http.Request) {
	project := r.PathValue("projectID")
	user, ok := auth.ProjectUserID(r.Context(), project)
	if !ok {
		http.Error(w, "Login required", http.StatusUnauthorized)
		return
	}
	var input struct {
		ClientID  string `json:"clientId"`
		Broadcast bool   `json:"shouldBroadcast"`
	}
	if err := decodeJSON(w, r, &input); err != nil || len(input.ClientID) > 128 {
		writeLinkedError(w, projects.ErrInvalid)
		return
	}
	if _, err := s.projects.OpenProject(r.Context(), user, project); err != nil {
		writeLinkedError(w, err)
		return
	}
	if err := s.allowLinkedOperation(r.Context(), user, project, "index"); err != nil {
		writeLinkedError(w, err)
		return
	}
	if input.Broadcast {
		s.projects.ReindexLinkedReferences(r.Context(), project, input.ClientID)
	}
	responseJSON(w, http.StatusOK, map[string]any{"projectId": project, "keys": []string{}})
}

func validSource(provider, group, format string) bool {
	switch provider {
	case Zotero:
		return (group == "" || zoteroID.MatchString(group)) && (format == "" || format == "bibtex" || format == "biblatex")
	case Mendeley:
		return (group == "" || mendeleyGroupID.MatchString(group)) && format == ""
	}
	return false
}

func (s *Service) importFile(ctx context.Context, user, project, parent, name, previous string, source projects.LinkedReference) (projects.File, error) {
	if err := s.requireProviderProject(ctx, source.Provider, project, user); err != nil {
		return projects.File{}, err
	}
	action := "create"
	if previous != "" {
		action = "refresh"
	}
	if err := s.allowLinkedOperation(ctx, user, project, action); err != nil {
		return projects.File{}, err
	}
	if s.LinkedFileEnabled(source.Provider) {
		body, err := s.loadLinkedFile(ctx, user, &source, previous != "")
		if err != nil {
			return projects.File{}, err
		}
		return s.projects.SaveLinkedReference(ctx, user, project, parent, name, previous, source, body)
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	credentials, err := s.account(ctx, source.Provider, user)
	if err != nil {
		return projects.File{}, err
	}
	body, err := s.providers[source.Provider].export(ctx, credentials, source.GroupID, source.Format)
	if err != nil {
		return projects.File{}, err
	}
	return s.projects.SaveLinkedReference(ctx, user, project, parent, name, previous, source, body)
}

func decodeJSON(w http.ResponseWriter, r *http.Request, destination any) error {
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<10))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(destination); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return projects.ErrInvalid
	}
	return nil
}

func responseJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeLinkedError(w http.ResponseWriter, err error) {
	status, message := http.StatusInternalServerError, "Importing references is not currently available"
	switch {
	case errors.Is(err, projects.ErrForbidden):
		status, message = http.StatusForbidden, "You do not have write access to this project"
	case errors.Is(err, errReconnect):
		responseJSON(w, http.StatusBadRequest, map[string]any{"relink": true, "message": "Reference account not linked"})
		return
	case errors.Is(err, errRateLimited):
		responseJSON(w, http.StatusTooManyRequests, map[string]string{"message": "rate_limited"})
		return
	case errors.Is(err, projects.ErrNotFound):
		status, message = http.StatusNotFound, "File or project not found"
	case errors.Is(err, projects.ErrReferenceImporter):
		status, message = http.StatusBadRequest, "You are not the user who originally imported this file"
	case errors.Is(err, projects.ErrUnlinkedFile), errors.Is(err, projects.ErrConflict):
		status, message = http.StatusConflict, "This file cannot be replaced"
	case errors.Is(err, projects.ErrInvalid), errors.Is(err, remotefiles.ErrAddress):
		status, message = http.StatusBadRequest, "The submitted data is not valid"
	case errors.Is(err, projects.ErrLimit):
		status, message = http.StatusBadRequest, "Too many files"
	case errors.Is(err, errTooLarge), errors.Is(err, projects.ErrUploadTooLarge), errors.Is(err, remotefiles.ErrTooLarge):
		status, message = http.StatusUnprocessableEntity, "File too large"
	case errors.Is(err, errRemote), errors.Is(err, remotefiles.ErrUnavailable):
		status, message = http.StatusBadGateway, "The remote service produced an error"
	case errors.Is(err, errLinkRate):
		status, message = http.StatusTooManyRequests, "Too many linked file requests"
	case errors.Is(err, errLinkCompile):
		status, message = http.StatusUnprocessableEntity, errLinkCompile.Error()
	}
	responseJSON(w, status, map[string]string{"message": message})
}
