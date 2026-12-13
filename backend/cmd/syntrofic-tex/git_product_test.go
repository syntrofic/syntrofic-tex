package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductGitBridgeWithNativeGit(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_GIT_PROJECT_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_GIT_PROJECT_TEST_DATABASE_URL to a disposable PostgreSQL database")
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	configureProductTestOIDC(t)
	t.Setenv("SYNTROFIC_TEX_FRONTEND_DIR", "")
	t.Setenv("SYNTROFIC_TEX_ENABLE_GIT_BRIDGE", "true")
	t.Setenv("SYNTROFIC_TEX_GIT_BRIDGE_DIR", t.TempDir())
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
	owner := createProductTestUser(t, db, "Native Git updater")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner.id)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner.id)
	}()
	projectService := projects.New(db)
	project, err := projectService.Create(ctx, owner.id, "Native Git project", "blank")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	defer closeProduct(handler)
	server := httptest.NewServer(handler)
	defer server.Close()

	account := func(method, path string, result any) {
		t.Helper()
		req := httptest.NewRequest(method, server.URL+path, http.NoBody)
		req.Header.Set("X-CSRF-Token", owner.csrf)
		req.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: owner.session})
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, req)
		if reply.Code != http.StatusOK {
			t.Fatalf("account endpoint %s returned %d", method, reply.Code)
		}
		if result != nil {
			if err := json.NewDecoder(reply.Body).Decode(result); err != nil {
				t.Fatal(err)
			}
		}
	}
	var generated struct{ AccessToken string }
	const tokenPath = "/oauth/personal-access-tokens"
	account(http.MethodPost, tokenPath, &generated)
	authHeader := base64.StdEncoding.EncodeToString([]byte("git:" + generated.AccessToken))
	if generated.AccessToken == "" {
		t.Fatal("missing Git token")
	}

	workdir := t.TempDir()
	native := func(directory string, args ...string) ([]byte, error) {
		command := exec.CommandContext(ctx, git, args...)
		command.Dir = directory
		env := slices.DeleteFunc(os.Environ(), func(item string) bool {
			return strings.HasPrefix(item, "GIT_TRACE") || strings.HasPrefix(item, "GIT_CURL_VERBOSE=")
		})
		command.Env = append(env, "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1",
			"GIT_CONFIG_GLOBAL="+os.DevNull,
			"GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+authHeader)
		return command.CombinedOutput()
	}
	mustRun := func(directory string, args ...string) {
		t.Helper()
		if output, err := native(directory, args...); err != nil {
			t.Fatalf("native git %s failed: %v\n%s", args[0], err, output)
		}
	}

	repositoryURL := server.URL + "/git/" + project.ID
	local := filepath.Join(workdir, "work")
	mustRun(workdir, "clone", repositoryURL, local)
	file := filepath.Join(local, "main.tex")
	content := []byte("\\documentclass{article}\n\\begin{document}\nNative Git change 中文\n\\end{document}\n")
	if err := os.WriteFile(file, content, 0644); err != nil {
		t.Fatal(err)
	}
	mustRun(local, "add", "main.tex")
	mustRun(local, "-c", "user.name=Local Git", "-c", "user.email=local@example.test", "commit", "-m", "edit locally")
	mustRun(local, "push", "origin", "HEAD")
	current, err := projectService.Snapshot(ctx, owner.id, project.ID)
	if err != nil || len(current.Files) != 1 || !bytes.Equal(current.Files[0].Content, content) {
		t.Fatalf("native push did not reach the editor's PostgreSQL file: %v", err)
	}

	online := "Saved by the Go editor"
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := collaboration.NewStore(db).ReplaceDocumentInTx(ctx, tx, project.ID, current.Files[0].ID, owner.id, online); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	mustRun(local, "pull", "--ff-only")
	pulled, err := os.ReadFile(file)
	if err != nil || string(pulled) != online {
		t.Fatalf("online edit did not reach the Git checkout: %v", err)
	}

	var tokens []struct {
		ID string `json:"_id"`
	}
	account(http.MethodGet, tokenPath, &tokens)
	if len(tokens) != 1 || tokens[0].ID == "" {
		t.Fatal("created token is missing from the owner's list")
	}
	account(http.MethodDelete, tokenPath+"/"+tokens[0].ID, nil)
	if _, err := native(local, "ls-remote", "origin"); err == nil {
		t.Fatal("Git accepted the revoked token")
	}
	for _, secret := range []string{"", generated.AccessToken} {
		request := httptest.NewRequest(http.MethodGet, repositoryURL+"/info/refs?service=git-upload-pack", http.NoBody)
		if secret != "" {
			request.SetBasicAuth("git", secret)
		}
		reply := httptest.NewRecorder()
		handler.ServeHTTP(reply, request)
		if reply.Code != http.StatusUnauthorized {
			t.Fatalf("unauthorized Git advertisement returned %d", reply.Code)
		}
	}
}
