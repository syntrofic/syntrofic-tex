package projects

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestProjectExpiryRetiresOnlyUnreferencedImagesWithRetry(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_TRASH_EXPIRY_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_TRASH_EXPIRY_DATABASE_URL to a disposable PostgreSQL database")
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
	var random [16]byte
	rand.Read(random[:])
	imageID := fmt.Sprintf("%x-%x-%x-%x-%x", random[:4], random[4:6], random[6:8], random[8:10], random[10:])
	owner := id()
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users(id,issuer,subject) VALUES ($1,'expiry-fixture',$1)`, owner); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.projects WHERE owner_id=$1`, owner)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, owner)
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.project_image_retirements WHERE object_id=$1`, imageID)
	}()

	var attempts atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1/tokens":
			_ = json.NewEncoder(w).Encode(map[string]any{"access_token": "local-image-fixture", "expires_at": time.Now().Add(time.Hour)})
		case r.Method == http.MethodDelete && r.URL.Path == "/v1/objects/"+imageID && r.Header.Get("Authorization") == "Bearer local-image-fixture":
			if attempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			t.Errorf("unexpected local image request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer api.Close()
	images, err := NewImageStore(api.URL, "fixture", "local-only")
	if err != nil {
		t.Fatal(err)
	}
	service := NewWithImageStore(db, images)
	create := func(name string) string {
		t.Helper()
		project, err := service.Create(ctx, owner, name, "blank")
		if err != nil {
			t.Fatal(err)
		}
		return project.ID
	}
	old, fresh := create("Expired project"), create("Recoverable project")
	entry := id()
	if _, err := db.ExecContext(ctx, `WITH inserted AS (
		INSERT INTO syntrofic_tex.project_entries(project_id,id,parent_id,kind,name,asset)
		SELECT $1,$2,id,'file','fixture.png',$3 FROM syntrofic_tex.project_entries WHERE project_id=$1 AND parent_id IS NULL
		RETURNING project_id,id
	), stored AS (
		INSERT INTO syntrofic_tex.project_attachments(project_id,entry_id,git_hash,content_type,image_object_id)
		SELECT project_id,id,repeat('0',40),'image/png',$4 FROM inserted
	)
	UPDATE syntrofic_tex.projects SET revision=revision+1 WHERE id=$1`, old, entry, uploadedAsset, imageID); err != nil {
		t.Fatal(err)
	}
	clone, err := service.cloneProject(ctx, owner, old, "Shared image copy", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.deleteProject(ctx, owner, old); err != nil {
		t.Fatal(err)
	}
	if err := service.deleteProject(ctx, owner, fresh); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET deleted_at=CURRENT_TIMESTAMP-interval '91 days' WHERE id=$1`, old); err != nil {
		t.Fatal(err)
	}
	before := time.Now().AddDate(0, 0, -90)
	if n, err := service.ExpireDeletedProjects(ctx, before); err != nil || n != 1 {
		t.Fatalf("expired projects=%d, %v", n, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.projects WHERE id=$1`, old).Scan(new(string)); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("expired project survived: %v", err)
	}
	if _, err := service.AdminSetProjectDeleted(ctx, owner, fresh, false, func(*sql.Tx) error { return nil }); err != nil {
		t.Fatalf("new tombstone is no longer recoverable: %v", err)
	}
	if err := service.drainRetiredProjectImages(ctx); err != nil || attempts.Load() != 0 {
		t.Fatalf("image retained by clone was selected for deletion: %v / %d", err, attempts.Load())
	}
	if err := service.deleteProject(ctx, owner, clone.ID); err != nil {
		t.Fatal(err)
	}
	if err := service.AdminPurgeProject(ctx, clone.ID, func(*sql.Tx, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if err := service.drainRetiredProjectImages(ctx); !errors.Is(err, ErrImageStoreUnavailable) || attempts.Load() != 1 {
		t.Fatalf("expected durable retry after local service failure: %v / %d", err, attempts.Load())
	}
	if err := service.drainRetiredProjectImages(ctx); err != nil || attempts.Load() != 1 {
		t.Fatalf("backoff did not defer retry: %v / %d", err, attempts.Load())
	}
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.project_image_retirements SET next_attempt_at=CURRENT_TIMESTAMP WHERE object_id=$1`, imageID); err != nil {
		t.Fatal(err)
	}
	if err := service.drainRetiredProjectImages(ctx); err != nil || attempts.Load() != 2 {
		t.Fatalf("durable image retry did not finish: %v / %d", err, attempts.Load())
	}
	var queued bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM syntrofic_tex.project_image_retirements WHERE object_id=$1)`, imageID).Scan(&queued); err != nil || queued {
		t.Fatalf("retired image remains queued: %v / %v", queued, err)
	}
}
