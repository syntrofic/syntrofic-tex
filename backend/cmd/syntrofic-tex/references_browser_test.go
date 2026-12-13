package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductReferenceIntegrations(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_REFERENCES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_REFERENCES_TEST_DATABASE_URL to a local PostgreSQL database")
	}
	ctx := t.Context()
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	configureProductTestOIDC(t)
	t.Setenv("SYNTROFIC_TEX_PUBLIC_URL", "http://127.0.0.1:8080")
	t.Setenv("SYNTROFIC_TEX_REFERENCES_KEY", base64.RawURLEncoding.EncodeToString(bytes.Repeat([]byte{1}, 32)))
	t.Setenv("SYNTROFIC_TEX_ZOTERO_CLIENT_ID", "test-zotero")
	t.Setenv("SYNTROFIC_TEX_ZOTERO_CLIENT_SECRET", "test-zotero-secret")
	t.Setenv("SYNTROFIC_TEX_MENDELEY_CLIENT_ID", "test-mendeley")
	t.Setenv("SYNTROFIC_TEX_MENDELEY_CLIENT_SECRET", "test-mendeley-secret")
	provider := &referenceFixture{}
	upstream := httptest.NewServer(http.HandlerFunc(provider.serve))
	defer upstream.Close()
	endpoint, _ := url.Parse(upstream.URL)
	handler, err := newProductWithReferencesClient(ctx, db, &http.Client{Transport: referenceTestTransport{endpoint}})
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	owner := createProductTestUser(t, db, "Reference owner")
	secondSession := createProductTestSession(t, db, owner.id)
	editor := createProductTestUser(t, db, "Reference editor")
	reader := createProductTestUser(t, db, "Reference reader")
	outside := createProductTestUser(t, db, "Reference outsider")
	projectService := projects.New(db)
	apiProject, err := projectService.Create(ctx, owner.id, "Reference fixture", "")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec("DELETE FROM syntrofic_tex.projects WHERE owner_id=$1", owner.id)
		_, _ = db.Exec("DELETE FROM syntrofic_tex.users WHERE id IN ($1,$2,$3,$4)", owner.id, editor.id, reader.id, outside.id)
	}()
	_, err = db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id,user_id,role)
		VALUES ($1,$2,'readAndWrite'),($1,$3,'readOnly')`, apiProject.ID, editor.id, reader.id)
	if err != nil {
		t.Fatal(err)
	}
	projectPath := "/project/" + apiProject.ID
	createPath := projectPath + "/linked_file"
	view, err := projectService.OpenProject(ctx, owner.id, apiProject.ID)
	if err != nil {
		t.Fatal(err)
	}
	folderID := view.RootFolder[0].ID
	projectBody := func(name, service, group string) string {
		return fmt.Sprintf(`{"name":%q,"parent_folder_id":%q,"provider":%q,"data":{"group_id":%q}}`, name, folderID, service, group)
	}
	send := func(who productTestUser, method, path, body string, expected int) *httptest.ResponseRecorder {
		t.Helper()
		response := referenceAppRequest(ctx, handler, who, method, path, body)
		if response.Code != expected {
			t.Fatalf("%s %s returned %d instead of %d: %s", method, path, response.Code, expected, response.Body)
		}
		return response
	}
	send(productTestUser{}, http.MethodGet, "/system/features", "", http.StatusUnauthorized)
	features := send(owner, http.MethodGet, "/system/features", "", http.StatusOK)
	var enabled map[string]bool
	if err := json.Unmarshal(features.Body.Bytes(), &enabled); err != nil || !enabled["zotero"] || !enabled["mendeley"] {
		t.Fatal("the original module did not receive the enabled provider flags")
	}
	send(reader, http.MethodPost, createPath, projectBody("reader.bib", "zotero", ""), http.StatusForbidden)
	send(outside, http.MethodPost, createPath, projectBody("outsider.bib", "zotero", ""), http.StatusForbidden)
	send(owner, http.MethodGet, "/zotero/groups", "", http.StatusForbidden)
	redirect := func(path, stateParam string) string {
		t.Helper()
		start := send(owner, http.MethodGet, path, "", http.StatusFound)
		target, err := url.Parse(start.Header().Get("Location"))
		if err != nil || target.Query().Get(stateParam) == "" {
			t.Fatalf("authorize redirect missing %s: %s", stateParam, start.Header().Get("Location"))
		}
		return target.Query().Get(stateParam)
	}
	assertRedirect := func(who productTestUser, path, result string) {
		t.Helper()
		response := send(who, http.MethodGet, path, "", http.StatusFound)
		if response.Header().Get("Location") != result {
			t.Fatalf("unexpected callback redirect: %s", response.Header().Get("Location"))
		}
	}
	token := redirect("/user/zotero/oauth", "oauth_token")
	callback := "/user/zotero/oauth/callback?oauth_token=" + url.QueryEscape(token) + "&oauth_verifier=fixture-verifier"
	assertRedirect(secondSession, callback, "/user/settings?oauth-error=zotero#references")
	assertRedirect(owner, callback, "/user/settings?oauth-complete=zotero#references")
	assertRedirect(owner, callback, "/user/settings?oauth-error=zotero#references")
	if n := provider.zoteroExchanges.Load(); n != 1 {
		t.Fatalf("expected one real provider exchange for the authorized callback, got %d", n)
	}
	zgroups := send(owner, http.MethodGet, "/zotero/groups", "", http.StatusOK)
	if !strings.Contains(zgroups.Body.String(), "Zotero fixture group") {
		t.Fatalf("missing Zotero groups: %s", zgroups.Body)
	}

	var linkedFile struct {
		ID string `json:"new_file_id"`
	}
	readID := func(response *httptest.ResponseRecorder) string {
		t.Helper()
		linkedFile.ID = ""
		if err := json.Unmarshal(response.Body.Bytes(), &linkedFile); err != nil || linkedFile.ID == "" {
			t.Fatalf("linked file response: %s", response.Body)
		}
		return linkedFile.ID
	}
	first := readID(send(owner, http.MethodPost, createPath, projectBody("papers.bib", "zotero", "19"), http.StatusOK))
	var originalRevision int64
	if err := db.QueryRowContext(ctx, `SELECT revision FROM syntrofic_tex.projects WHERE id=$1`, apiProject.ID).Scan(&originalRevision); err != nil {
		t.Fatal(err)
	}
	history := send(owner, http.MethodGet, projectPath+"/latest/history", "", http.StatusOK)
	if !strings.Contains(history.Body.String(), `"metadata":{"provider":"zotero","group_id":"19","importer_id":"`+owner.id+`"`) {
		t.Fatalf("missing linked metadata in the browser history snapshot: %s", history.Body)
	}
	refresh := createPath + "/" + first + "/refresh"
	send(editor, http.MethodPost, refresh, "{}", http.StatusBadRequest)
	send(reader, http.MethodPost, refresh, "{}", http.StatusForbidden)
	provider.zoteroVersion.Store(1)
	replacement := readID(send(owner, http.MethodPost, refresh, `{"shouldReindexReferences":true,"clientId":"fixture-browser"}`, http.StatusOK))
	if replacement == first {
		t.Fatal("refresh should replace the binary project file")
	}
	send(owner, http.MethodPost, refresh, "{}", http.StatusNotFound)
	view, err = projectService.OpenProject(ctx, owner.id, apiProject.ID)
	if err != nil {
		t.Fatal(err)
	}
	files := view.RootFolder[0].Files
	if len(files) != 1 || files[0].ID != replacement || files[0].LinkedFileData == nil ||
		files[0].LinkedFileData.ImporterID != owner.id || files[0].LinkedFileData.GroupID != "19" {
		t.Fatalf("missing refreshed source metadata in original file tree: %+v", files)
	}
	blob := projectPath + "/blob/" + files[0].Hash
	bibliography := send(reader, http.MethodGet, blob, "", http.StatusOK).Body.String()
	if !strings.Contains(bibliography, "zotero_updated") || !strings.Contains(bibliography, "zotero_page_two") ||
		strings.Contains(bibliography, "noauthor_notitle_nodate") {
		t.Fatalf("unexpected paginated Zotero BibTeX: %s", bibliography)
	}
	send(outside, http.MethodGet, blob, "", http.StatusNotFound)
	send(reader, http.MethodPost, projectPath+"/references/indexAll", `{"shouldBroadcast":true}`, http.StatusOK)
	send(outside, http.MethodPost, projectPath+"/references/indexAll", `{"shouldBroadcast":true}`, http.StatusForbidden)
	send(editor, http.MethodPost, projectPath+"/revert_file",
		fmt.Sprintf(`{"version":%d,"pathname":"papers.bib"}`, originalRevision), http.StatusOK)
	view, err = projectService.OpenProject(ctx, owner.id, apiProject.ID)
	if err != nil {
		t.Fatal(err)
	}
	restored := view.RootFolder[0].Files[0]
	if restored.ID == replacement || restored.LinkedFileData == nil || restored.LinkedFileData.ImporterID != owner.id {
		t.Fatalf("restoring a reference changed its original importer: %+v", restored)
	}
	original := send(owner, http.MethodGet, projectPath+"/blob/"+restored.Hash, "", http.StatusOK).Body.String()
	if !strings.Contains(original, "zotero_initial") || strings.Contains(original, "zotero_updated") {
		t.Fatalf("restored bibliography has the wrong content: %s", original)
	}
	send(editor, http.MethodPost, createPath+"/"+restored.ID+"/refresh", "{}", http.StatusBadRequest)
	send(owner, http.MethodPost, createPath+"/"+restored.ID+"/refresh", "{}", http.StatusOK)
	restoredCopy := send(editor, http.MethodPost, projectPath+"/restore_file",
		fmt.Sprintf(`{"version":%d,"pathname":"papers.bib"}`, originalRevision), http.StatusOK)
	var copiedDocument struct {
		ID   string `json:"id"`
		Type string `json:"type"`
	}
	if err := json.Unmarshal(restoredCopy.Body.Bytes(), &copiedDocument); err != nil || copiedDocument.ID == "" || copiedDocument.Type != "doc" {
		t.Fatalf("legacy restore should import an ordinary editable bibliography: %s", restoredCopy.Body)
	}

	state := redirect("/user/mendeley/oauth", "state")
	params := url.Values{"state": {state}, "code": {"fixture-code"}}
	assertRedirect(owner, "/user/mendeley/oauth/callback?"+params.Encode(), "/user/settings?oauth-complete=mendeley#references")
	var groupRequests sync.WaitGroup
	for range 5 {
		groupRequests.Go(func() {
			response := referenceAppRequest(ctx, handler, owner, http.MethodGet, "/mendeley/groups", "")
			if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "Mendeley fixture group") {
				t.Errorf("Mendeley groups returned %d: %s", response.Code, response.Body)
			}
		})
	}
	groupRequests.Wait()
	if n := provider.mendeleyRefresh.Load(); n != 1 {
		t.Fatalf("expected one refresh across group requests, got %d", n)
	}
	mendeleyFileID := readID(send(owner, http.MethodPost, createPath, projectBody("mendeley.bib", "mendeley", "group-fixture"), http.StatusOK))
	view, err = projectService.OpenProject(ctx, owner.id, apiProject.ID)
	if err != nil {
		t.Fatal(err)
	}
	mendeleyBibliography := ""
	for _, file := range view.RootFolder[0].Files {
		if file.ID == mendeleyFileID {
			mendeleyBibliography = send(owner, http.MethodGet, projectPath+"/blob/"+file.Hash, "", http.StatusOK).Body.String()
		}
	}
	if !strings.Contains(mendeleyBibliography, "mendeley_page_one") || !strings.Contains(mendeleyBibliography, "mendeley_page_two") {
		t.Fatalf("unexpected paginated Mendeley BibTeX: %s", mendeleyBibliography)
	}
	var enabledCredentials []byte
	if err := db.QueryRowContext(ctx, `SELECT credentials FROM syntrofic_tex.reference_accounts WHERE user_id=$1 AND provider='mendeley'`, owner.id).Scan(&enabledCredentials); err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(enabledCredentials, []byte("fixture-mendeley")) {
		t.Fatal("provider tokens reached PostgreSQL in plaintext")
	}
	send(owner, http.MethodPost, "/zotero/unlink", "", http.StatusOK)
	send(owner, http.MethodPost, "/mendeley/unlink", "", http.StatusOK)
	send(owner, http.MethodGet, "/zotero/groups", "", http.StatusForbidden)
	send(owner, http.MethodGet, "/mendeley/groups", "", http.StatusForbidden)
	if n := provider.zoteroRevocations.Load(); n != 1 {
		t.Fatalf("expected one Zotero key revocation, got %d", n)
	}

	if chrome := os.Getenv("SYNTROFIC_TEX_CHROME"); chrome != "" && os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") != "" {
		project, err := projectService.Create(ctx, owner.id, "Reference browser fixture", "")
		if err != nil {
			t.Fatal(err)
		}
		server := httptest.NewServer(handler)
		defer server.Close()
		repo, err := filepath.Abs("../../..")
		if err != nil {
			t.Fatal(err)
		}
		browser := exec.CommandContext(ctx, "node",
			filepath.Join(repo, "backend", "frontend", "test-references.cjs"),
			filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"),
			chrome, server.URL, project.ID)
		browser.Env = append(os.Environ(), "SYNTROFIC_TEX_REFERENCE_BROWSER_SESSION="+owner.session)
		if output, err := browser.CombinedOutput(); err != nil {
			t.Fatalf("original reference integration browser failed: %v\n%s", err, output)
		}
	}
}

func referenceAppRequest(ctx context.Context, handler http.Handler, user productTestUser, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	if user.session != "" {
		r.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: user.session})
		r.Header.Set("X-CSRF-Token", user.csrf)
	}
	if body != "" {
		r.Header.Set("Content-Type", "application/json")
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, r)
	return response
}

type referenceTestTransport struct{ endpoint *url.URL }

func (f referenceTestTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	switch r.URL.Hostname() {
	case "www.zotero.org", "api.zotero.org", "api.mendeley.com":
	default:
		return nil, errors.New("unexpected fixture host")
	}
	req := r.Clone(r.Context())
	req.Host, req.URL.Host, req.URL.Scheme = f.endpoint.Host, f.endpoint.Host, f.endpoint.Scheme
	return http.DefaultTransport.RoundTrip(req)
}

type referenceFixture struct {
	zoteroExchanges   atomic.Int32
	zoteroRevocations atomic.Int32
	zoteroVersion     atomic.Int32
	mendeleyRefresh   atomic.Int32
}

func (f *referenceFixture) serve(w http.ResponseWriter, r *http.Request) {
	citations := func(name string) {
		_, _ = fmt.Fprintf(w, "@article{%s,\n  title = {Fixture publication},\n}\n", name)
	}
	switch r.URL.Path {
	case "/oauth/request":
		header := r.Header.Get("Authorization")
		if r.Method != http.MethodPost || !strings.Contains(header, "oauth_consumer_key=\"test-zotero\"") ||
			!strings.Contains(header, "oauth_callback=") || !strings.Contains(header, "oauth_signature=") {
			http.Error(w, "invalid request exchange", http.StatusUnauthorized)
			return
		}
		_, _ = fmt.Fprint(w, "oauth_token=fixture-request&oauth_token_secret=fixture-request-secret&oauth_callback_confirmed=true")
	case "/oauth/access":
		header := r.Header.Get("Authorization")
		if r.Method != http.MethodPost || !strings.Contains(header, "oauth_token=\"fixture-request\"") ||
			!strings.Contains(header, "oauth_verifier=\"fixture-verifier\"") ||
			!strings.Contains(header, "oauth_signature=") {
			http.Error(w, "invalid access exchange", http.StatusUnauthorized)
			return
		}
		f.zoteroExchanges.Add(1)
		_, _ = fmt.Fprint(w, "oauth_token=fixture-unused-oauth-token&oauth_token_secret=fixture-zotero-api-key&userID=42")
	case "/keys/current", "/users/42/groups", "/users/42/items", "/groups/19/items":
		if r.Header.Get("Zotero-API-Version") != "3" || r.Header.Get("Zotero-API-Key") != "fixture-zotero-api-key" {
			http.Error(w, "invalid Zotero API credentials", http.StatusForbidden)
			return
		}
		switch {
		case r.URL.Path == "/keys/current" && r.Method == http.MethodDelete:
			f.zoteroRevocations.Add(1)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/keys/current":
			_, _ = fmt.Fprint(w, `{"userID":42}`)
		case r.URL.Path == "/users/42/groups":
			_, _ = fmt.Fprint(w, `[{"id":19,"data":{"name":"Zotero fixture group"}}]`)
		case r.URL.Query().Get("format") != "bibtex":
			http.Error(w, "expected BibTeX export", http.StatusBadRequest)
		case r.URL.Query().Get("start") == "100":
			w.Header().Set("Total-Results", "101")
			citations("zotero_page_two")
		default:
			w.Header().Set("Total-Results", "101")
			_, _ = fmt.Fprint(w, "@misc{noauthor_notitle_nodate,\n}\n")
			if f.zoteroVersion.Load() == 0 {
				citations("zotero_initial")
			} else {
				citations("zotero_updated")
			}
		}
	case "/oauth/token":
		user, password, _ := r.BasicAuth()
		if r.Method != http.MethodPost || user != "test-mendeley" || password != "test-mendeley-secret" || r.ParseForm() != nil {
			http.Error(w, "invalid token exchange", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.Form.Get("grant_type") {
		case "authorization_code":
			if r.Form.Get("code") != "fixture-code" {
				http.Error(w, "bad fixture code", http.StatusBadRequest)
				return
			}
			_, _ = fmt.Fprint(w, `{"access_token":"fixture-mendeley-expiring","refresh_token":"fixture-mendeley-refresh","token_type":"bearer","expires_in":1}`)
		case "refresh_token":
			if r.Form.Get("refresh_token") != "fixture-mendeley-refresh" {
				http.Error(w, "bad fixture refresh", http.StatusBadRequest)
				return
			}
			f.mendeleyRefresh.Add(1)
			_, _ = fmt.Fprint(w, `{"access_token":"fixture-mendeley-access","refresh_token":"fixture-mendeley-rotated","token_type":"bearer","expires_in":3600}`)
		default:
			http.Error(w, "unknown fixture exchange", http.StatusBadRequest)
		}
	case "/groups", "/documents":
		if r.Header.Get("Authorization") != "Bearer fixture-mendeley-access" {
			http.Error(w, "invalid Mendeley API credentials", http.StatusForbidden)
			return
		}
		if r.URL.Path == "/groups" {
			_, _ = fmt.Fprint(w, `[{"id":"group-fixture","name":"Mendeley fixture group"}]`)
			return
		}
		if r.Header.Get("Accept") != "application/x-bibtex" || r.URL.Query().Get("view") != "bib" {
			http.Error(w, "expected BibTeX export", http.StatusBadRequest)
			return
		}
		if r.URL.Query().Get("page") != "2" {
			w.Header().Set("Link", `<https://api.mendeley.com/documents?view=bib&page=2>; rel="next"`)
			citations("mendeley_page_one")
		} else {
			citations("mendeley_page_two")
		}
	default:
		http.NotFound(w, r)
	}
}
