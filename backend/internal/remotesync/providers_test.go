package remotesync

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"

	"golang.org/x/oauth2"
)

func TestGitHubAndGitLabProviderRoutes(t *testing.T) {
	for _, name := range []string{GitHub, GitLab} {
		t.Run(name, func(t *testing.T) {
			owner, repo := "fixture-user", "fixture-user/private-paper"
			path := "/repos/" + repo
			if name == GitLab {
				path = "/projects/" + url.PathEscape(repo)
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer provider-fixture" {
					http.Error(w, "missing account authorization", http.StatusUnauthorized)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				reply := func(data any) { _ = json.NewEncoder(w).Encode(data) }
				raw := map[string]any{"name": "private-paper", "default_branch": "default-branch", "permissions": map[string]bool{"push": true}}
				if name == GitHub {
					raw["full_name"] = repo
				} else {
					raw["path_with_namespace"] = repo
				}
				route := r.URL.EscapedPath()
				switch {
				case r.Method == "GET" && route == "/v/user":
					reply(map[string]string{"login": owner, "username": owner})
				case name == GitHub && r.Method == "GET" && route == "/v/user/orgs":
					reply([]map[string]string{{"login": "fixture-org"}})
				case name == GitLab && r.Method == "GET" && route == "/v/groups":
					if r.URL.Query().Get("min_access_level") != "30" {
						t.Error("GitLab group permissions query missing")
					}
					reply([]map[string]string{{"full_path": "fixture-org"}})
				case name == GitHub && r.Method == "GET" && route == "/v/user/repos":
					reply([]any{raw})
				case name == GitLab && r.Method == "GET" && route == "/v/projects":
					if r.URL.Query().Get("membership") != "true" {
						t.Error("GitLab membership query missing")
					}
					reply([]any{raw})
				case name == GitLab && r.Method == "GET" && route == "/v/groups/fixture-org":
					reply(map[string]int{"id": 41})
				case r.Method == "GET" && route == "/v"+path:
					reply(raw)
				case name == GitLab && r.Method == "GET" && route == "/v"+path+"/repository/branches/default-branch":
					reply(map[string]bool{"can_push": true})
				case name == GitLab && r.Method == "POST" && route == "/v/projects":
					var input map[string]any
					if json.NewDecoder(r.Body).Decode(&input) != nil || input["namespace_id"] != float64(41) || input["visibility"] != "private" {
						t.Error("unexpected GitLab create request")
					}
					reply(raw)
				case name == GitHub && r.Method == "POST" && route == "/v/orgs/fixture-org/repos":
					var input map[string]any
					if json.NewDecoder(r.Body).Decode(&input) != nil || input["private"] != true || input["auto_init"] != true {
						t.Error("unexpected GitHub create request")
					}
					reply(raw)
				case name == GitHub && r.Method == "GET" && strings.HasSuffix(route, "/pulls"):
					if r.URL.Query().Get("head") != owner+":fixture-branch" {
						t.Error("GitHub conflict branch query missing")
					}
					reply([]map[string]int{{"number": 1}})
				case name == GitHub && r.Method == "GET" && strings.HasSuffix(route, "/pulls/1"):
					reply(map[string]bool{"merged": true})
				case name == GitLab && r.Method == "GET" && strings.HasSuffix(route, "/merge_requests"):
					if r.URL.Query().Get("source_branch") != "fixture-branch" || r.URL.Query().Get("state") != "merged" {
						t.Error("GitLab conflict branch query missing")
					}
					reply([]map[string]string{{"state": "merged"}})
				default:
					t.Errorf("unexpected provider route %s %s", r.Method, route)
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			origin, err := url.Parse(server.URL)
			check(t, err)
			provider, err := newProvider(origin, ProviderConfig{Name: name, WebURL: server.URL, APIURL: server.URL + "/v", ClientID: "app", ClientSecret: "local"})
			check(t, err)
			service := &Service{http: server.Client()}
			ctx := context.Background()
			token := "provider-fixture"
			identity, err := service.orgs(ctx, provider, token)
			check(t, err)
			if identity.Username != owner || !reflect.DeepEqual(identity.Organizations, []string{"fixture-org"}) {
				t.Fatalf("provider organizations = %+v", identity)
			}
			repos, err := service.repos(ctx, provider, token)
			check(t, err)
			if len(repos) != 1 || repos[0].FullName != repo || repos[0].DefaultBranchName != "default-branch" {
				t.Fatalf("normalized repo list = %+v", repos)
			}
			created, err := service.createRemoteRepo(ctx, provider, token, exportRequest{Name: "private-paper", Org: "fixture-org"})
			check(t, err)
			if created != repos[0] {
				t.Fatalf("created repo = %+v", created)
			}
			allowed, err := service.permitted(ctx, provider, credential{Token: oauth2.Token{AccessToken: token}, Login: owner}, repo, false)
			check(t, err)
			if !allowed {
				t.Fatal("missing provider write permission")
			}
			branch := "fixture-branch"
			merged, err := service.mergedPull(ctx, provider, token, linkState{Repository: repo, Branch: created.DefaultBranchName, ConflictBranch: &branch})
			check(t, err)
			if !merged {
				t.Fatal("provider did not report the merged conflict branch")
			}
		})
	}
}

func TestEmptyGitHubWebURLSelectsPublicHosts(t *testing.T) {
	public, err := url.Parse("https://editor.example.test")
	check(t, err)
	provider, err := newProvider(public, ProviderConfig{
		Name: GitHub, WebURL: "", ClientID: "fixture-client", ClientSecret: "fixture-secret",
	})
	check(t, err)
	if provider.oauth.Endpoint.AuthURL != "https://github.com/login/oauth/authorize" {
		t.Fatalf("authorize URL = %q", provider.oauth.Endpoint.AuthURL)
	}
	if got := provider.api.String(); got != "https://api.github.com" {
		t.Fatalf("API URL = %q", got)
	}
}

func TestSelfHostedInsecureHTTPAndProxyValidation(t *testing.T) {
	public, err := url.Parse("https://editor.example.test")
	check(t, err)
	if _, err := newProvider(public, ProviderConfig{
		Name: Gitea, WebURL: "http://gitea.internal:3000", ClientID: "c", ClientSecret: "s",
	}); err == nil {
		t.Fatal("expected http:// non-loopback URL to be rejected without AllowInsecureHTTP")
	}
	p, err := newProvider(public, ProviderConfig{
		Name: Gitea, WebURL: "http://gitea.internal:3000", ClientID: "c", ClientSecret: "s",
		AllowInsecureHTTP: true, ProxyURL: "http://proxy.internal:8080",
	})
	check(t, err)
	if p.web.String() != "http://gitea.internal:3000" || p.api.String() != "http://gitea.internal:3000/api/v1" || p.httpClient == nil {
		t.Fatalf("unexpected provider config: web=%s api=%s client=%v", p.web, p.api, p.httpClient)
	}
	if _, err := newProvider(public, ProviderConfig{
		Name: Gitea, WebURL: "https://gitea.example.test", ClientID: "c", ClientSecret: "s", ProxyURL: "ftp://bad-proxy",
	}); err == nil {
		t.Fatal("expected invalid proxy URL to fail")
	}
}
