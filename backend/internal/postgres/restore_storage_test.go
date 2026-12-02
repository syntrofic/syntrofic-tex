package postgres_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/collaboration"
	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func localPNG(t *testing.T) []byte {
	t.Helper()
	picture := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	picture.SetNRGBA(1, 1, color.NRGBA{R: 85, G: 123, B: 164, A: 255})
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, picture); err != nil {
		t.Fatal(err)
	}
	return encoded.Bytes()
}

func localPrivateImageStore(t *testing.T, directory string) *projects.ImageStore {
	t.Helper()
	const objectID = "9b29dcde-95ea-465c-8708-a8582e2aabcb"
	object := filepath.Join(directory, objectID)
	router := http.NewServeMux()
	router.HandleFunc("POST /v1/tokens", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "local-backup-fixture", "expires_at": time.Now().Add(time.Hour)})
	})
	router.HandleFunc("POST /v1/objects", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer local-backup-fixture" || r.Header.Get("Idempotency-Key") == "" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer r.MultipartForm.RemoveAll()
		file, _, err := r.FormFile("file")
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		defer file.Close()
		data, err := io.ReadAll(file)
		if err != nil || r.FormValue("options") != `{"visibility":"private"}` || os.WriteFile(object, data, 0600) != nil {
			w.WriteHeader(http.StatusUnprocessableEntity)
			return
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(map[string]any{"object_id": objectID, "visibility": "private", "bytes": len(data)})
	})
	router.HandleFunc("GET /v1/objects/"+objectID+"/content", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer local-backup-fixture" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		data, err := os.ReadFile(object)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	images, err := projects.NewImageStore(server.URL, "backup-fixture", "fixture-password")
	if err != nil {
		t.Fatal(err)
	}
	return images
}

func localGitRemote(t *testing.T, projectService *projects.Service, db *sql.DB, directory, projectID, owner string) string {
	t.Helper()
	backend := projectService.GitProjectBackend(collaboration.NewStore(db).ReplaceGitDocumentInTx)
	bridge, err := gitbridge.New(directory, func(_ context.Context, token string) (string, error) {
		if token != "local-backup-fixture" {
			return "", gitbridge.ErrForbidden
		}
		return owner, nil
	}, backend)
	if err != nil {
		t.Fatal(err)
	}
	router := http.NewServeMux()
	bridge.Register(router)
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)
	address := &url.URL{Scheme: "http", Host: server.Listener.Addr().String(), Path: "/git/" + projectID}
	address.User = url.UserPassword("git", "local-backup-fixture")
	return address.String()
}

func gitCommand(t *testing.T, directory string, arguments ...string) string {
	t.Helper()
	command := exec.CommandContext(t.Context(), "git", arguments...)
	command.Dir = directory
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null")
	output, err := command.CombinedOutput()
	if err != nil {
		t.Fatalf("Git fixture command failed: %v\n%s", err, output)
	}
	return strings.TrimSpace(string(output))
}
