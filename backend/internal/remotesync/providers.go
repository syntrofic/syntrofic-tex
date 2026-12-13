package remotesync

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/integrations"
	"golang.org/x/oauth2"
)

type provider struct {
	name       string
	web, api   *url.URL
	oauth      oauth2.Config
	httpClient *http.Client
}

func newProvider(public *url.URL, cfg ProviderConfig) (*provider, error) {
	p := &provider{name: cfg.Name}
	host, apiPath, authorize, token := "", "", "/login/oauth/authorize", "/login/oauth/access_token"
	switch cfg.Name {
	case GitHub:
		host = "https://github.com"
		apiPath = "/api/v3"
		p.oauth.Scopes = []string{"repo", "read:org"}
	case GitLab:
		host = "https://gitlab.com"
		apiPath = "/api/v4"
		authorize, token = "/oauth/authorize", "/oauth/token"
		p.oauth.Scopes = []string{"api"}
	case Gitea:
		host = "https://gitea.com"
		apiPath = "/api/v1"
		p.oauth.Scopes = []string{"write:user", "write:organization", "write:repository"}
	default:
		return nil, errors.New("unsupported remote Git provider")
	}
	if cfg.ClientID == "" || cfg.ClientSecret == "" {
		return nil, fmt.Errorf("missing configuration for %s OAuth", cfg.Name)
	}
	if cfg.WebURL == "" {
		cfg.WebURL = host
	}
	var err error
	p.web, err = configuredProviderURL(cfg.WebURL, cfg.AllowInsecureHTTP)
	if err != nil {
		return nil, err
	}
	if cfg.APIURL == "" {
		cfg.APIURL = p.web.JoinPath(apiPath).String()
		if p.name == GitHub && p.web.Host == "github.com" {
			cfg.APIURL = "https://api.github.com"
		}
	}
	p.api, err = configuredProviderURL(cfg.APIURL, cfg.AllowInsecureHTTP)
	if err != nil {
		return nil, err
	}
	if cfg.ProxyURL != "" {
		proxy, err := url.Parse(cfg.ProxyURL)
		if err != nil || (proxy.Scheme != "http" && proxy.Scheme != "https") || proxy.Host == "" {
			return nil, fmt.Errorf("invalid proxy URL for %s", cfg.Name)
		}
		transport := http.DefaultTransport.(*http.Transport).Clone()
		transport.Proxy = http.ProxyURL(proxy)
		p.httpClient = integrations.NoRedirectClient(&http.Client{
			Timeout:   45 * time.Second,
			Transport: transport,
		}, 45*time.Second)
	}
	p.oauth.ClientID, p.oauth.ClientSecret = cfg.ClientID, cfg.ClientSecret
	p.oauth.RedirectURL = public.JoinPath("user", p.name+"-sync", "oauth2", "callback").String()
	p.oauth.Endpoint = oauth2.Endpoint{AuthURL: p.web.JoinPath(authorize).String(), TokenURL: p.web.JoinPath(token).String(), AuthStyle: oauth2.AuthStyleInParams}
	return p, nil
}

type identity struct {
	Username      string   `json:"user"`
	Organizations []string `json:"orgs"`
}

type repository struct {
	Name              string `json:"name"`
	FullName          string `json:"fullName"`
	DefaultBranchName string `json:"defaultBranchName"`
}

type remoteRepo struct {
	Name        string `json:"name"`
	Full        string `json:"full_name"`
	Namespace   string `json:"path_with_namespace"`
	Branch      string `json:"default_branch"`
	Empty       bool   `json:"empty"`
	Permissions struct {
		Push  bool `json:"push"`
		Admin bool `json:"admin"`
	} `json:"permissions"`
}

func (r remoteRepo) normalized() repository {
	full := r.Full
	if full == "" {
		full = r.Namespace
	}
	return repository{Name: r.Name, FullName: full, DefaultBranchName: r.Branch}
}

func (s *Service) api(ctx context.Context, p *provider, token, method, target string, payload, out any) error {
	var body io.Reader
	if payload != nil {
		encoded, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimSuffix(p.api.String(), "/")+target, body)
	if err != nil {
		return gitbridge.ErrInvalid
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	response, err := s.client(p).Do(req)
	if err != nil {
		return errRemoteUnavailable
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return errUnauthenticated
	case http.StatusForbidden:
		return gitbridge.ErrForbidden
	case http.StatusNotFound:
		return errRemoteNotFound
	case http.StatusConflict:
		return gitbridge.ErrConflict
	case http.StatusUnprocessableEntity, http.StatusBadRequest:
		return gitbridge.ErrInvalid
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return errRemoteUnavailable
	}
	if out == nil {
		return nil
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 8<<20)).Decode(out); err != nil {
		return errRemoteUnavailable
	}
	return nil
}

var repoPart = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func validRepository(name string) bool {
	pieces := strings.Split(name, "/")
	if len(pieces) < 2 || len(pieces) > 15 || len(name) > 512 {
		return false
	}
	for _, part := range pieces {
		if !validRepoPart(part) {
			return false
		}
	}
	return true
}

func validRepoPart(part string) bool {
	return repoPart.MatchString(part) && part != "." && part != ".."
}

func (s *Service) remoteDetails(ctx context.Context, p *provider, token, repo string) (remoteRepo, error) {
	var result remoteRepo
	if !validRepository(repo) {
		return result, gitbridge.ErrInvalid
	}
	endpoint := "/repos/" + repo
	if p.name == GitLab {
		endpoint = "/projects/" + url.PathEscape(repo)
	}
	err := s.api(ctx, p, token, http.MethodGet, endpoint, nil, &result)
	return result, err
}

func (s *Service) getIdentity(ctx context.Context, p *provider, token string) (string, error) {
	var user struct {
		Login    string `json:"login"`
		Username string `json:"username"`
	}
	err := s.api(ctx, p, token, http.MethodGet, "/user", nil, &user)
	if user.Login != "" {
		return user.Login, err
	}
	if err == nil && user.Username == "" {
		err = errRemoteUnavailable
	}
	return user.Username, err
}

func (s *Service) orgs(ctx context.Context, p *provider, token string) (identity, error) {
	user, err := s.getIdentity(ctx, p, token)
	result := identity{Username: user, Organizations: []string{}}
	if err != nil {
		return result, err
	}
	endpoint := "/user/orgs"
	filter := ""
	if p.name == GitLab {
		endpoint = "/groups"
		filter = "&min_access_level=30"
	}
	for page := 1; page <= 50; page++ {
		var rows []struct {
			Login    string `json:"login"`
			Name     string `json:"name"`
			FullPath string `json:"full_path"`
			Username string `json:"username"`
		}
		err = s.api(ctx, p, token, http.MethodGet, fmt.Sprintf("%s?per_page=50&limit=50&page=%d%s", endpoint, page, filter), nil, &rows)
		if err != nil {
			return result, err
		}
		for _, row := range rows {
			name := row.Login
			if name == "" {
				name = row.Username
			}
			if name == "" {
				name = row.FullPath
			}
			if name == "" {
				name = row.Name
			}
			if !validRepository("org/" + name) {
				continue
			}
			if p.name == Gitea {
				var capabilities struct {
					Create bool `json:"can_create_repository"`
				}
				path := "/users/" + url.PathEscape(user) + "/orgs/" + url.PathEscape(name) + "/permissions"
				if err := s.api(ctx, p, token, http.MethodGet, path, nil, &capabilities); err != nil {
					return result, err
				}
				if !capabilities.Create {
					continue
				}
			}
			result.Organizations = append(result.Organizations, name)
		}
		if len(rows) < 50 {
			break
		}
	}
	return result, nil
}

func (s *Service) repos(ctx context.Context, p *provider, token string) ([]repository, error) {
	endpoint := "/user/repos?"
	if p.name == GitLab {
		endpoint = "/projects?membership=true&simple=true&order_by=last_activity_at&"
	}
	result := []repository{}
	for page := 1; page <= 50; page++ {
		var rows []remoteRepo
		if err := s.api(ctx, p, token, http.MethodGet, fmt.Sprintf("%sper_page=50&limit=50&page=%d", endpoint, page), nil, &rows); err != nil {
			return nil, err
		}
		for _, row := range rows {
			repo := row.normalized()
			if !row.Empty && validRepository(repo.FullName) && repo.DefaultBranchName != "" {
				result = append(result, repo)
			}
		}
		if len(rows) < 50 {
			break
		}
	}
	return result, nil
}

type exportRequest struct {
	Name        string `json:"name"`
	Description string `json:"description"`
	Org         string `json:"org"`
	IsPublic    bool   `json:"isPublic"`
}

func (s *Service) createRemoteRepo(ctx context.Context, p *provider, token string, input exportRequest) (repository, error) {
	if !validRepoPart(input.Name) || len(input.Description) > 2000 {
		return repository{}, gitbridge.ErrInvalid
	}
	endpoint := "/user/repos"
	payload := map[string]any{"name": input.Name, "description": input.Description, "private": !input.IsPublic, "auto_init": p.name == GitHub}
	if p.name == GitLab {
		endpoint = "/projects"
		if input.IsPublic {
			payload["visibility"] = "public"
		} else {
			payload["visibility"] = "private"
		}
		delete(payload, "private")
		delete(payload, "auto_init")
		if input.Org != "" {
			if !validRepository("org/" + input.Org) {
				return repository{}, gitbridge.ErrInvalid
			}
			var namespace struct {
				ID int `json:"id"`
			}
			if err := s.api(ctx, p, token, http.MethodGet, "/groups/"+url.PathEscape(input.Org), nil, &namespace); err != nil {
				return repository{}, err
			}
			payload["namespace_id"] = namespace.ID
		}
	} else if input.Org != "" {
		if !validRepoPart(input.Org) {
			return repository{}, gitbridge.ErrInvalid
		}
		endpoint = "/orgs/" + url.PathEscape(input.Org) + "/repos"
	}
	var raw remoteRepo
	if err := s.api(ctx, p, token, http.MethodPost, endpoint, payload, &raw); err != nil {
		return repository{}, err
	}
	result := raw.normalized()
	if result.DefaultBranchName == "" {
		result.DefaultBranchName = "main"
	}
	if !validRepository(result.FullName) {
		return repository{}, errRemoteUnavailable
	}
	return result, nil
}

func (s *Service) mergedPull(ctx context.Context, p *provider, token string, state linkState) (bool, error) {
	if state.ConflictBranch == nil {
		return false, nil
	}
	branch := *state.ConflictBranch
	var merged bool
	var err error
	switch p.name {
	case Gitea:
		var pull struct {
			Merged bool `json:"merged"`
		}
		path := "/repos/" + state.Repository + "/pulls/" + url.PathEscape(state.Branch) + "/" + url.PathEscape(branch)
		err = s.api(ctx, p, token, http.MethodGet, path, nil, &pull)
		merged = pull.Merged
	case GitLab:
		var pulls []struct {
			State string `json:"state"`
		}
		query := url.Values{"state": {"merged"}, "source_branch": {branch}, "target_branch": {state.Branch}}
		path := "/projects/" + url.PathEscape(state.Repository) + "/merge_requests?" + query.Encode()
		err = s.api(ctx, p, token, http.MethodGet, path, nil, &pulls)
		merged = len(pulls) > 0
	case GitHub:
		var pulls []struct {
			Number int `json:"number"`
		}
		owner, _, _ := strings.Cut(state.Repository, "/")
		query := url.Values{"state": {"closed"}, "head": {owner + ":" + branch}, "base": {state.Branch}}
		path := "/repos/" + state.Repository + "/pulls"
		err = s.api(ctx, p, token, http.MethodGet, path+"?"+query.Encode(), nil, &pulls)
		if err == nil && len(pulls) > 0 {
			var pull struct {
				Merged bool `json:"merged"`
			}
			err = s.api(ctx, p, token, http.MethodGet, fmt.Sprintf("%s/%d", path, pulls[0].Number), nil, &pull)
			merged = pull.Merged
		}
	}
	if errors.Is(err, errRemoteNotFound) {
		return false, nil
	}
	return merged, err
}
