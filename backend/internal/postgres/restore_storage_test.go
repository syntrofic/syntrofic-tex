package postgres_test

import (
	"bytes"
	"context"
	"database/sql"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"strings"
	"testing"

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
	store, err := projects.NewDirectoryImageStore(directory)
	if err != nil {
		t.Fatal(err)
	}
	return store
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
