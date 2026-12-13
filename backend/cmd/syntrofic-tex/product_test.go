package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductProjectListUsesPostgreSQLSession(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_PRODUCT_TEST_DATABASE_URL")
	artifactDir := os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR")
	if dsn == "" || artifactDir == "" {
		t.Skip("set SYNTROFIC_TEX_PRODUCT_TEST_DATABASE_URL and SYNTROFIC_TEX_FRONTEND_DIR to run the product test")
	}
	db, err := postgres.Open(dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := t.Context()
	if err := postgres.Migrate(ctx, db, slog.New(slog.DiscardHandler)); err != nil {
		t.Fatal(err)
	}
	if err := compilejobs.Migrate(ctx, db); err != nil {
		t.Fatal(err)
	}
	discovery := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/.well-known/openid-configuration" {
			http.NotFound(w, r)
			return
		}
		origin := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": origin, "authorization_endpoint": origin + "/authorize",
			"token_endpoint": origin + "/token", "jwks_uri": origin + "/jwks",
		})
	}))
	defer discovery.Close()
	t.Setenv("SYNTROFIC_TEX_OIDC_ISSUER", discovery.URL)
	t.Setenv("SYNTROFIC_TEX_OIDC_CLIENT_ID", "local-test")
	t.Setenv("SYNTROFIC_TEX_OIDC_CLIENT_SECRET", "local-test")
	t.Setenv("SYNTROFIC_TEX_OIDC_REDIRECT_URL", "http://127.0.0.1:8080/auth/callback")
	app, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(app)
	handler := httpapp.NewHandler(db.PingContext, app, nil)

	var randomID [12]byte
	rand.Read(randomID[:])
	user := hex.EncodeToString(randomID[:])
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.users (id, issuer, subject, first_name, last_name)
		VALUES ($1, $2, $1, 'TeX', 'Local')`, user, discovery.URL); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec("DELETE FROM syntrofic_tex.projects WHERE owner_id = $1", user)
		_, _ = db.Exec("DELETE FROM syntrofic_tex.users WHERE id = $1", user)
	}()
	var tokenBytes [32]byte
	rand.Read(tokenBytes[:])
	token := base64.RawURLEncoding.EncodeToString(tokenBytes[:])
	hash := sha256.Sum256([]byte(token))
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.sessions (token_hash, user_id, expires_at)
		VALUES ($1, $2, CURRENT_TIMESTAMP + interval '1 hour')`, hash[:], user); err != nil {
		t.Fatal(err)
	}

	request := func(method, path, body, csrf string, signedIn bool) *httptest.ResponseRecorder {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if signedIn {
			req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: token})
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		if csrf != "" {
			req.Header.Set("X-CSRF-Token", csrf)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, req)
		return response
	}
	checkStatus := func(response *httptest.ResponseRecorder, want int) {
		t.Helper()
		if response.Code != want {
			t.Fatalf("status = %d, want %d: %s", response.Code, want, response.Body)
		}
	}
	checkStatus(request("GET", "/healthz", "", "", false), 204)
	checkStatus(request("GET", "/project", "", "", false), 303)
	page := request("GET", "/project", "", "", true)
	checkStatus(page, 200)
	meta := regexp.MustCompile(`<meta name="ol-csrfToken" content="([0-9a-f]+)"`).FindStringSubmatch(page.Body.String())
	if len(meta) != 2 || !strings.Contains(page.Body.String(), user) {
		t.Fatal("the upstream page is missing authenticated user metadata or CSRF token")
	}
	const newProject = `{"projectName":"Go backed upstream project","template":"none"}`
	checkStatus(request("POST", "/project/new", newProject, "", true), 403)
	created := request("POST", "/project/new", newProject, meta[1], true)
	checkStatus(created, 200)
	var result struct {
		ID string `json:"project_id"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &result); err != nil || result.ID == "" {
		t.Fatalf("unexpected project response: %s", created.Body)
	}
	list := request("POST", "/api/project", `{"sort":{"by":"lastUpdated","order":"desc"}}`, meta[1], true)
	checkStatus(list, 200)
	if !strings.Contains(list.Body.String(), "Go backed upstream project") {
		t.Fatalf("created project missing from the upstream project list contract: %s", list.Body)
	}
	checkStatus(request("GET", "/system/messages", "", "", true), 200)
	checkStatus(request("GET", "/project/"+result.ID+"/metadata", "", "", true), 200)
	if os.Getenv("SYNTROFIC_TEX_PRODUCT_TEST_PANDOC") == "1" {
		verifyProductConversions(t, db, handler, user, token, meta[1], result.ID)
	}
	if os.Getenv("SYNTROFIC_TEX_PRODUCT_TEST_REAL_COMPILE") == "1" {
		wordCountURL := "/project/" + result.ID + "/wordcount?rootResourcePath=%2Fmain.tex"
		checkStatus(request("GET", wordCountURL, "", "", false), http.StatusUnauthorized)
		countReply := request("GET", wordCountURL, "", "", true)
		checkStatus(countReply, http.StatusOK)
		var count struct {
			TeXCount compilejobs.WordCount `json:"texcount"`
		}
		if err := json.Unmarshal(countReply.Body.Bytes(), &count); err != nil ||
			count.TeXCount.Headers != 2 || count.TeXCount.HeadWords != 5 || count.TeXCount.Errors != 0 {
			t.Fatalf("upstream word count contract did not include the document heading: %s", countReply.Body)
		}
		compiled := request("POST", "/project/"+result.ID+"/compile", `{"stopOnFirstError":true}`, meta[1], true)
		checkStatus(compiled, 200)
		var build struct {
			Status      string `json:"status"`
			ID          string `json:"buildId"`
			OutputFiles []struct {
				Path string `json:"path"`
				URL  string `json:"url"`
			} `json:"outputFiles"`
		}
		if err := json.Unmarshal(compiled.Body.Bytes(), &build); err != nil || build.Status != "success" {
			t.Fatalf("local gVisor compilation failed: %s", compiled.Body)
		}
		for _, artifact := range build.OutputFiles {
			if artifact.Path == "output.pdf" {
				pdf := request("GET", artifact.URL, "", "", true)
				checkStatus(pdf, 200)
				if !strings.HasPrefix(pdf.Body.String(), "%PDF-") {
					t.Fatal("compile artifact was missing its PDF header")
				}
				build.Status = "verified"
				break
			}
		}
		if build.Status != "verified" {
			t.Fatal("upstream compile response omitted the PDF")
		}
		if os.Getenv("SYNTROFIC_TEX_PRODUCT_TEST_POPPLER") == "1" {
			compilations, err := compilejobs.New(db, projects.New(db))
			if err != nil {
				t.Fatal(err)
			}
			snapshot, pdf, err := compilations.TemplateBuild(ctx, user, result.ID, build.ID)
			if err != nil || snapshot.RootDocumentPath != "main.tex" ||
				!strings.HasPrefix(string(pdf), "%PDF-") {
				t.Fatalf("template build did not load its immutable input and PDF: %v", err)
			}
			preview, thumbnail, err := compilations.RenderTemplatePreviews(ctx, user, result.ID, build.ID)
			if err != nil || len(preview) == 0 || len(thumbnail) == 0 {
				t.Fatalf("template preview worker did not return both raster sizes: %v", err)
			}
		}
		syncBase := "/project/" + result.ID + "/sync/"
		sourceQuery := url.Values{"buildId": {build.ID}, "file": {"main.tex"}, "line": {"12"}, "column": {"1"}}
		forwardURL := syncBase + "code?" + sourceQuery.Encode()
		checkStatus(request("GET", forwardURL, "", "", false), http.StatusUnauthorized)
		forward := request("GET", forwardURL, "", "", true)
		checkStatus(forward, http.StatusOK)
		var view struct {
			PDF []compilejobs.PDFPosition `json:"pdf"`
		}
		if err := json.Unmarshal(forward.Body.Bytes(), &view); err != nil || len(view.PDF) == 0 {
			t.Fatalf("source did not resolve to the PDF: %s", forward.Body)
		}
		position := view.PDF[0]
		pdfQuery := url.Values{"buildId": {build.ID}, "page": {fmt.Sprint(position.Page)},
			"h": {fmt.Sprintf("%.4f", position.H)}, "v": {fmt.Sprintf("%.4f", position.V)}}
		reverse := request("GET", syncBase+"pdf?"+pdfQuery.Encode(), "", "", true)
		checkStatus(reverse, http.StatusOK)
		var edit struct {
			Code []compilejobs.CodePosition `json:"code"`
		}
		if err := json.Unmarshal(reverse.Body.Bytes(), &edit); err != nil ||
			len(edit.Code) == 0 || edit.Code[0].File != "main.tex" || edit.Code[0].Line <= 0 {
			t.Fatalf("PDF did not resolve to the compiled source: %s", reverse.Body)
		}
		sourceQuery.Set("file", "../main.tex")
		checkStatus(request("GET", syncBase+"code?"+sourceQuery.Encode(), "", "", true), http.StatusBadRequest)
		sourceQuery.Set("file", "missing.tex")
		checkStatus(request("GET", syncBase+"code?"+sourceQuery.Encode(), "", "", true), http.StatusNotFound)

		projectPath := "/project/" + result.ID
		autoCompileURL := projectPath + "/compile?auto_compile=true"
		readBuildID := func(reply *httptest.ResponseRecorder) string {
			t.Helper()
			checkStatus(reply, http.StatusOK)
			var result struct {
				ID     string `json:"buildId"`
				Status string `json:"status"`
			}
			if err := json.Unmarshal(reply.Body.Bytes(), &result); err != nil ||
				result.ID == "" || result.Status != compilejobs.StatusSuccess {
				t.Fatalf("preview compile failed: %s", reply.Body)
			}
			return result.ID
		}
		const sameOptions = `{"stopOnFirstError":true}`
		if cached := readBuildID(request("POST", autoCompileURL, sameOptions, meta[1], true)); cached != build.ID {
			t.Fatalf("automatic compile did not reuse the identical snapshot: %s", cached)
		}
		clearURL := projectPath + "/output"
		checkStatus(request("DELETE", clearURL, "", "", true), http.StatusForbidden)
		checkStatus(request("DELETE", clearURL, "", meta[1], true), http.StatusOK)
		if fresh := readBuildID(request("POST", autoCompileURL, sameOptions, meta[1], true)); fresh == build.ID {
			t.Fatal("clearing the preview cache reused an old build")
		}
		checkStatus(request("GET", projectPath+"/build/"+build.ID+"/output/output.pdf", "", "", true), http.StatusOK)
	}

	if chrome := os.Getenv("SYNTROFIC_TEX_CHROME"); chrome != "" {
		server := httptest.NewServer(handler)
		defer server.Close()
		repo, err := filepath.Abs("../../..")
		if err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(ctx, "node",
			filepath.Join(repo, "backend", "frontend", "test-project-list.cjs"),
			filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"),
			chrome, server.URL, "Go backed upstream project", result.ID)
		command.Env = append(os.Environ(), "SYNTROFIC_TEX_BROWSER_TEST_SESSION="+token)
		if output, err := command.CombinedOutput(); err != nil {
			t.Fatalf("original project list failed against the product handler: %v\n%s", err, output)
		}

		projectView, err := projects.New(db).OpenProject(ctx, user, result.ID)
		if err != nil || projectView.RootDocID == nil {
			t.Fatalf("open created project: %v", err)
		}
		editorMetadata, err := json.Marshal(map[string]string{
			"_id": result.ID, "name": "Go backed upstream project",
			"rootDoc_id": *projectView.RootDocID, "saveMarker": "% 从原版编辑器保存",
			"expectedLine": `\section{Introduction}`,
		})
		if err != nil {
			t.Fatal(err)
		}
		editor := exec.CommandContext(ctx, "node",
			filepath.Join(repo, "backend", "frontend", "test-editor.cjs"),
			filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"),
			chrome, server.URL, string(editorMetadata))
		editor.Env = append(os.Environ(), "SYNTROFIC_TEX_BROWSER_TEST_SESSION="+token)
		if output, err := editor.CombinedOutput(); err != nil {
			t.Fatalf("original editor failed against the product handler: %v\n%s", err, output)
		}
		if os.Getenv("SYNTROFIC_TEX_PRODUCT_TEST_PANDOC") == "1" {
			conversion := exec.CommandContext(ctx, "node",
				filepath.Join(repo, "backend", "frontend", "test-document-conversion.cjs"),
				filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"),
				chrome, server.URL)
			conversion.Env = append(os.Environ(), "SYNTROFIC_TEX_BROWSER_TEST_SESSION="+token)
			if output, err := conversion.CombinedOutput(); err != nil {
				t.Fatalf("original document conversion flow failed: %v\n%s", err, output)
			}
		}
	}
}
