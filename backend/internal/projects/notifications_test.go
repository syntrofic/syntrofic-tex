package projects

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestRenderNotificationHTML_EscapesOptions(t *testing.T) {
	rendered := renderNotificationHTML("notification_project_invite", map[string]any{
		"userName":    `<script>alert(1)</script>`,
		"projectName": `Paper & "Notes"`,
	})
	if strings.Contains(rendered, "<script>") {
		t.Fatalf("expected HTML escaping, got %q", rendered)
	}
	if !strings.Contains(rendered, `&lt;script&gt;alert(1)&lt;/script&gt;`) {
		t.Fatalf("missing escaped userName in %q", rendered)
	}
	if !strings.Contains(rendered, `Paper &amp; &#34;Notes&#34;`) {
		t.Fatalf("missing escaped projectName in %q", rendered)
	}
}

func TestDefaultAndFilterProjectNotificationPreferences(t *testing.T) {
	defaults := DefaultProjectNotificationPreferences()
	if len(defaults) != 10 {
		t.Fatalf("expected 10 default preference keys, got %d", len(defaults))
	}
	for k, v := range defaults {
		if !v {
			t.Fatalf("expected %s to default true", k)
		}
	}
	filtered := filterProjectNotificationPreferences(map[string]bool{
		"commentCreatedOnProject": false,
		"unknownKey":              false,
	})
	if len(filtered) != 1 || filtered["commentCreatedOnProject"] {
		t.Fatalf("unexpected filtered preferences: %#v", filtered)
	}
}

func TestNotificationsHTTP_AuthAndValidation(t *testing.T) {
	svc := New(nil)
	mux := http.NewServeMux()
	svc.Register(mux, nil)

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/notifications"},
		{http.MethodGet, "/notifications/0123456789abcdef01234567"},
		{http.MethodDelete, "/notifications/0123456789abcdef01234567"},
		{http.MethodGet, "/notifications/preferences/project/0123456789abcdef01234567"},
		{http.MethodPost, "/notifications/preferences/project/0123456789abcdef01234567"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{"commentCreatedOnProject":false}`))
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusUnauthorized {
			t.Fatalf("%s %s without user = %d, want 401", tc.method, tc.path, res.Code)
		}
	}

	userID := "0123456789abcdef01234567"
	req := httptest.NewRequest(http.MethodPost, "/notifications/preferences/project/0123456789abcdef01234567", strings.NewReader(`{"commentCreatedOnProject":"bad"}`))
	req.SetPathValue("projectID", "0123456789abcdef01234567")
	res := httptest.NewRecorder()
	svc.saveProjectNotificationPrefsHTTP(res, req, userID)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("POST invalid preference type = %d, want 400", res.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/notifications/preferences/project/0123456789abcdef01234567", strings.NewReader(`{"unknown":false}`))
	req.SetPathValue("projectID", "0123456789abcdef01234567")
	res = httptest.NewRecorder()
	svc.saveProjectNotificationPrefsHTTP(res, req, userID)
	if res.Code != http.StatusBadRequest {
		t.Fatalf("POST unknown preference keys = %d, want 400", res.Code)
	}

	// Nil DB must fail closed with 503 rather than masking unavailability as 200 [].
	listRec := httptest.NewRecorder()
	svc.listNotificationsHTTP(listRec, httptest.NewRequest(http.MethodGet, "/notifications", nil), userID)
	if listRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil-DB GET /notifications = %d, want 503", listRec.Code)
	}
	dismissRec := httptest.NewRecorder()
	svc.dismissNotificationHTTP(dismissRec, httptest.NewRequest(http.MethodDelete, "/notifications/"+userID, nil), userID)
	if dismissRec.Code != http.StatusServiceUnavailable {
		t.Fatalf("nil-DB DELETE /notifications = %d, want 503", dismissRec.Code)
	}
}

func TestNotificationsAndProjectPrefsWithPostgreSQL(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for PostgreSQL notification integration tests")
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

	randHex := func() string {
		var b [12]byte
		_, _ = rand.Read(b[:])
		return hex.EncodeToString(b[:])
	}
	ownerID, outsiderID := randHex(), randHex()
	for _, uid := range []string{ownerID, outsiderID} {
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'notif-test', $1)`, uid); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.users WHERE id IN ($1, $2)`, ownerID, outsiderID)
	}()

	svc := New(db)
	proj, err := svc.Create(ctx, ownerID, "Notifications PG Test", "blank")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.projects WHERE id = $1`, proj.ID)
	}()

	if err := svc.CreateNotification(ctx, ownerID, "k1", "notification_project_invite", map[string]any{"projectName": "First"}); err != nil {
		t.Fatal(err)
	}
	// Upsert same key refreshes options rather than creating a duplicate row.
	if err := svc.CreateNotification(ctx, ownerID, "k1", "notification_project_invite", map[string]any{"projectName": "Updated"}); err != nil {
		t.Fatal(err)
	}
	list, err := svc.ListNotifications(ctx, ownerID)
	if err != nil || len(list) != 1 || list[0].MessageOpts["projectName"] != "Updated" {
		t.Fatalf("List after upsert = %+v, err=%v", list, err)
	}
	got, err := svc.GetNotification(ctx, ownerID, list[0].ID)
	if err != nil || got.Key != "k1" || !strings.Contains(got.HTML, "Updated") {
		t.Fatalf("Get = %+v, err=%v", got, err)
	}
	if err := svc.DismissNotification(ctx, ownerID, list[0].ID); err != nil {
		t.Fatal(err)
	}
	if _, err := svc.GetNotification(ctx, ownerID, list[0].ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after Dismiss, got %v", err)
	}

	prefs, err := svc.ProjectNotificationPreferences(ctx, ownerID, proj.ID)
	if err != nil || len(prefs) != 10 || !prefs["commentCreatedOnProject"] {
		t.Fatalf("default ProjectPrefs = %+v, err=%v", prefs, err)
	}
	if err := svc.SaveProjectNotificationPreferences(ctx, ownerID, proj.ID, map[string]bool{"commentCreatedOnProject": false}); err != nil {
		t.Fatal(err)
	}
	updatedPrefs, err := svc.ProjectNotificationPreferences(ctx, ownerID, proj.ID)
	if err != nil || updatedPrefs["commentCreatedOnProject"] || !updatedPrefs["trackChangesCreatedOnProject"] {
		t.Fatalf("updated ProjectPrefs = %+v, err=%v", updatedPrefs, err)
	}
	if _, err := svc.ProjectNotificationPreferences(ctx, outsiderID, proj.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for non-member, got %v", err)
	}
}
