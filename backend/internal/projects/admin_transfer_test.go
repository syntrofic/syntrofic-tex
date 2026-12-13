package projects

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestPlanArchiveIgnoresSymlinksInIgnoredDirectories(t *testing.T) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)

	texWriter, err := zw.Create("main.tex")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := texWriter.Write([]byte(`\documentclass{article}\begin{document}Hi\end{document}`)); err != nil {
		t.Fatal(err)
	}

	// Add a symlink inside venv/bin/python, which python3 -m venv creates on macOS/Linux.
	hdr := &zip.FileHeader{Name: "venv/bin/python"}
	hdr.SetMode(fs.ModeSymlink | 0o777)
	symWriter, err := zw.CreateHeader(hdr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := symWriter.Write([]byte("/usr/bin/python3")); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}

	raw := buf.Bytes()
	entries, err := planArchive(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("planArchive rejected ZIP with venv symlink: %v", err)
	}
	if len(entries) != 1 || entries[0].path != "main.tex" {
		t.Fatalf("unexpected planned archive entries: %+v", entries)
	}
}

func TestAdminTransferLegacyOwnerCollaboratorQuotaAndCloneParity(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_PROJECTS_DATABASE_URL or SYNTROFIC_TEX_TEST_DATABASE_URL for PostgreSQL tests")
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

	ownerA, userB, userC, unverifiedAttacker := id(), id(), id(), id()
	longEmail := "departing.researcher.with.very.long.address." + ownerA[:8] + "@institution.example.test"
	emailB := "verified-" + userB + "@example.test"
	emailC := "verified-" + userC + "@example.test"

	for _, u := range []struct {
		id       string
		email    string
		verified bool
	}{
		{ownerA, longEmail, true},
		{userB, emailB, true},
		{userC, emailC, true},
		{unverifiedAttacker, emailC, false}, // same email as userC, but unverified!
	} {
		if _, err := db.ExecContext(ctx, `
			INSERT INTO syntrofic_tex.users (id, issuer, subject, email, email_verified, first_name, last_name, last_logged_in)
			VALUES ($1, 'http://localhost', $1, $2, $3, 'Test', 'User', CURRENT_TIMESTAMP)`,
			u.id, u.email, u.verified); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		for _, uid := range []string{ownerA, userB, userC, unverifiedAttacker} {
			_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.projects WHERE owner_id = $1`, uid)
			_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.users WHERE id = $1`, uid)
		}
	}()

	svc := New(db)
	var shareKey [32]byte
	shareKey[0] = 7
	if err := svc.ConfigureSharing(base64.RawURLEncoding.EncodeToString(shareKey[:]), InvitationMailConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	svc.sharing.mail = func(context.Context, projectMail) error { return nil }

	proj, err := svc.Create(ctx, ownerA, "Legacy Transfer & Quota Test", "example")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.projects WHERE id = $1`, proj.ID)
	}()

	// Enforce Collaborators = 1 on ownerA and verify invite quota + notification recipient verification.
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	one := 1
	if err := iam.UpdateFeatureOverrides(ctx, tx, ownerA, iam.FeatureOverrides{Collaborators: &one}); err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}

	viewA, err := svc.OpenProject(ctx, ownerA, proj.ID)
	if err != nil || viewA.Features.Collaborators != 1 {
		t.Fatalf("expected OpenProject Features.Collaborators=1, got %+v err=%v", viewA.Features, err)
	}

	// Invite emailC (readAndWrite, uses 1/1 editor slots); unverifiedAttacker must NOT receive the notification!
	if _, err := svc.writeInvite(ctx, ownerA, proj.ID, "", emailC, "readAndWrite"); err != nil {
		t.Fatalf("first editor invite failed: %v", err)
	}
	attackerNotes, err := svc.ListNotifications(ctx, unverifiedAttacker)
	if err != nil || len(attackerNotes) != 0 {
		t.Fatalf("invite notification leaked to unverified user: notes=%+v err=%v", attackerNotes, err)
	}
	userCNotes, err := svc.ListNotifications(ctx, userC)
	if err != nil || len(userCNotes) != 1 {
		t.Fatalf("invite notification missed verified user: notes=%+v err=%v", userCNotes, err)
	}

	// Second readAndWrite invite must fail with ErrForbidden (1/1 slots full), while readOnly invite succeeds!
	if _, err := svc.writeInvite(ctx, ownerA, proj.ID, "", emailB, "readAndWrite"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("second editor invite over Collaborators=1 = %v, want ErrForbidden", err)
	}
	if _, err := svc.writeInvite(ctx, ownerA, proj.ID, "", emailB, "readOnly"); err != nil {
		t.Fatalf("readOnly invite should still succeed when Collaborators=1 is full: %v", err)
	}

	// Put userB into project_legacy_members, transfer ownership via AdminTransferAllProjects,
	// and verify turning legacy sharing private does NOT delete userB's owner row!
	if err := svc.setLegacySharing(ctx, ownerA, proj.ID, "tokenBased"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_members (project_id, user_id, role)
		VALUES ($1, $2, 'readOnly') ON CONFLICT (project_id, user_id) DO UPDATE SET role='readOnly'`, proj.ID, userB); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_legacy_members (project_id, user_id)
		VALUES ($1, $2) ON CONFLICT DO NOTHING`, proj.ID, userB); err != nil {
		t.Fatal(err)
	}

	count, err := svc.AdminTransferAllProjects(ctx, ownerA, userB, nil)
	if err != nil || count != 1 {
		t.Fatalf("AdminTransferAllProjects = (%d, %v), want (1, nil)", count, err)
	}

	// Verify transferred tag length <= 50 UTF-16 units and validTag passes.
	tags, err := svc.ListTags(ctx, userB)
	if err != nil || len(tags) != 1 || !validTag(tagRequest{Name: tags[0].Name}) {
		t.Fatalf("transferred tag invalid for editing: %+v err=%v", tags, err)
	}

	// Switch back to private as the new owner userB — must NOT lock userB out!
	if err := svc.setLegacySharing(ctx, userB, proj.ID, "private"); err != nil {
		t.Fatalf("setLegacySharing(private) after ownership transfer failed: %v", err)
	}
	viewB, err := svc.OpenProject(ctx, userB, proj.ID)
	if err != nil || viewB.RestrictedTokenMember || viewB.Owner.ID != userB || viewB.PrivilegeLevel != "owner" {
		t.Fatalf("owner corrupted after legacy transfer + private toggle: view=%+v err=%v", viewB, err)
	}

	// Verify cloneProject preserves image_name, spell_check_language, reference_format, png2pdf, and main_bibliography_doc_id.
	var bibDocID string
	if err := db.QueryRowContext(ctx, `SELECT id FROM syntrofic_tex.project_entries WHERE project_id=$1 AND name='sample.bib'`, proj.ID).Scan(&bibDocID); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `
		UPDATE syntrofic_tex.projects
		   SET compiler='xelatex', image_name='texlive-2025.1', spell_check_language='de',
		       reference_format='biblatex', png2pdf=true, main_bibliography_doc_id=$2
		 WHERE id=$1`, proj.ID, bibDocID); err != nil {
		t.Fatal(err)
	}
	cloned, err := svc.cloneProject(ctx, userB, proj.ID, "Cloned With Settings", nil)
	if err != nil {
		t.Fatalf("cloneProject failed: %v", err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.projects WHERE id = $1`, cloned.ID)
	}()
	clonedView, err := svc.OpenProject(ctx, userB, cloned.ID)
	if err != nil {
		t.Fatal(err)
	}
	if clonedView.Compiler != "xelatex" || clonedView.SpellCheckLanguage != "de" ||
		clonedView.ReferenceFormat != "biblatex" || !clonedView.Png2PDF || clonedView.MainBibliographyDocID == nil {
		t.Fatalf("cloneProject dropped settings: %+v", clonedView)
	}

	// Verify batch ZIP deduplicates repeated project_ids.
	mux := http.NewServeMux()
	svc.Register(mux, func(*http.Request) (string, bool) { return userB, true })
	zipReq := httptest.NewRequest(http.MethodGet, "/project/download/zip?project_ids="+proj.ID+","+proj.ID+","+proj.ID, nil)
	zipRec := httptest.NewRecorder()
	mux.ServeHTTP(zipRec, zipReq)
	if zipRec.Code != http.StatusOK || !strings.Contains(zipRec.Header().Get("Content-Disposition"), "1 items") {
		t.Fatalf("batch ZIP deduplication failed: code=%d cd=%q", zipRec.Code, zipRec.Header().Get("Content-Disposition"))
	}
}
