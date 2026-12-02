package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/jpeg"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/compilejobs"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestProductTemplateGalleryInOriginalBrowser(t *testing.T) {
	dsn, chrome := os.Getenv("SYNTROFIC_TEX_TEST_TEMPLATES_BROWSER_DATABASE_URL"), os.Getenv("SYNTROFIC_TEX_CHROME")
	if dsn == "" || chrome == "" || os.Getenv("SYNTROFIC_TEX_FRONTEND_DIR") == "" {
		t.Skip("set the local gallery browser database, Chrome and frontend artifacts")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 85*time.Second)
	defer cancel()
	configureProductTestOIDC(t)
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
	manager := createProductTestUser(t, db, "Template manager")
	reader := createProductTestUser(t, db, "Template reader")
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.templates WHERE owner_id=$1`, manager.id)
		for _, userID := range []string{manager.id, reader.id} {
			_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, userID)
			_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, userID)
		}
	}()
	t.Setenv("SYNTROFIC_TEX_TEMPLATE_MANAGER_IDS", manager.id)
	t.Setenv("SYNTROFIC_TEX_TEMPLATE_CATEGORIES", "journals")
	imageServer := httptest.NewServer(templateImageFixture())
	defer imageServer.Close()
	t.Setenv("SYNTROFIC_TEX_IMAGE_SERVICE_URL", imageServer.URL)
	t.Setenv("SYNTROFIC_TEX_IMAGE_SERVICE_NAME", "local")
	t.Setenv("SYNTROFIC_TEX_IMAGE_SERVICE_PASSWORD", "local-test-password")
	projectService, err := newProjects(db)
	if err != nil {
		t.Fatal(err)
	}
	name := "Editor template " + manager.id[:10]
	source, err := projectService.Create(ctx, manager.id, name, "blank")
	if err != nil {
		t.Fatal(err)
	}
	ordinaryProject, err := projectService.Create(ctx, reader.id, "Ordinary "+name, "blank")
	if err != nil {
		t.Fatal(err)
	}
	handler, err := newProduct(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(handler)
	defer server.Close()
	if os.Getenv("SYNTROFIC_TEX_TEST_TEMPLATES_REAL_WORKER") != "1" {
		compiler, err := compilejobs.New(db, projects.New(db))
		if err != nil {
			t.Fatal(err)
		}
		workerContext, stop := context.WithCancel(ctx)
		worker := make(chan error, 1)
		go func() { worker <- compiler.RunWorker(workerContext, templateFixtureCompiler{}, 1) }()
		defer func() {
			stop()
			if err := <-worker; err != nil && ctx.Err() == nil {
				t.Error(err)
			}
		}()
	}

	repo, err := filepath.Abs("../../..")
	if err != nil {
		t.Fatal(err)
	}
	fixture, err := json.Marshal(map[string]string{"name": name, "source": source.ID, "ordinaryProject": ordinaryProject.ID})
	if err != nil {
		t.Fatal(err)
	}
	browser := exec.CommandContext(ctx, "node", filepath.Join(repo, "backend", "frontend", "test-template-gallery.cjs"),
		filepath.Join(repo, "prototypes", "collaboration", "node_modules", "playwright-core"), chrome, server.URL, string(fixture))
	browser.Env = append(os.Environ(), "SYNTROFIC_TEX_TEMPLATE_TEST_MANAGER="+manager.session, "SYNTROFIC_TEX_TEMPLATE_TEST_READER="+reader.session)
	if output, err := browser.CombinedOutput(); err != nil {
		t.Fatalf("original template gallery browser test: %v\n%s", err, output)
	}
}

type templateFixtureCompiler struct{ guestFixtureCompiler }

func (templateFixtureCompiler) RenderTemplatePreviews(context.Context, []byte) ([]byte, []byte, error) {
	var thumb bytes.Buffer
	err := jpeg.Encode(&thumb, image.NewGray(image.Rect(0, 0, 20, 30)), nil)
	return thumb.Bytes(), thumb.Bytes(), err
}

func templateImageFixture() http.Handler {
	stored := map[string][]byte{}
	next := 0
	var mutex sync.Mutex
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mutex.Lock()
		defer mutex.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "local-token", "expires_at": time.Now().Add(time.Hour)})
		case r.Method == http.MethodPost && r.URL.Path == "/v1/objects":
			file, _, err := r.FormFile("file")
			if err != nil {
				http.Error(w, "invalid mock upload", 400)
				return
			}
			defer file.Close()
			data, err := io.ReadAll(io.LimitReader(file, 1<<20))
			if err != nil {
				http.Error(w, "invalid mock preview", 400)
				return
			}
			next++
			id := fmt.Sprintf("00000000-0000-4000-8000-%012d", next)
			stored[id] = data
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(map[string]any{"object_id": id, "visibility": "private", "bytes": len(data)})
		case strings.HasPrefix(r.URL.Path, "/v1/objects/"):
			id := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/v1/objects/"), "/content")
			if r.Method == http.MethodDelete {
				delete(stored, id)
				w.WriteHeader(http.StatusNoContent)
			} else if data, ok := stored[id]; ok {
				_, _ = w.Write(data)
			} else {
				http.NotFound(w, r)
			}
		default:
			http.NotFound(w, r)
		}
	})
}
