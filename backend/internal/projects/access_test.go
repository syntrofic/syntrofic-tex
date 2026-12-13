package projects

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"log/slog"
	"os"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestFeaturesForProjectAndAuthorizeActionTx(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for PostgreSQL project access tests")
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

	randID := func() string {
		var b [12]byte
		_, _ = rand.Read(b[:])
		return hex.EncodeToString(b[:])
	}
	ownerID, readerID, legacyID, outsiderID := randID(), randID(), randID(), randID()
	for _, uid := range []string{ownerID, readerID, legacyID, outsiderID} {
		if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject) VALUES ($1, 'access-test', $1)`, uid); err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.users WHERE id = ANY($1::text[])`,
			[]string{ownerID, readerID, legacyID, outsiderID})
	}()

	svc := New(db)
	var shareKey [32]byte
	shareKey[0] = 9
	if err := svc.ConfigureSharing(base64.RawURLEncoding.EncodeToString(shareKey[:]), InvitationMailConfig{}, nil); err != nil {
		t.Fatal(err)
	}
	proj, err := svc.Create(ctx, ownerID, "AuthorizeAction Test", "blank")
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.projects WHERE id = $1`, proj.ID)
	}()
	if err := svc.setLegacySharing(ctx, ownerID, proj.ID, "tokenBased"); err != nil {
		t.Fatal(err)
	}

	if err := postgres.ExecTx(ctx, db, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_members (project_id, user_id, role) VALUES ($1,$2,'readOnly'),($1,$3,'readAndWrite')`,
			proj.ID, readerID, legacyID); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO syntrofic_tex.project_legacy_members (project_id, user_id) VALUES ($1,$2)`, proj.ID, legacyID); err != nil {
			return err
		}
		timeout := 240
		return iam.UpdateFeatureOverrides(ctx, tx, ownerID, iam.FeatureOverrides{CompileTimeout: &timeout})
	}); err != nil {
		t.Fatal(err)
	}

	eff, err := FeaturesForProject(ctx, db, proj.ID, 180)
	if err != nil || eff.CompileTimeout != 240 {
		t.Fatalf("FeaturesForProject = %+v, err=%v", eff, err)
	}

	if err := postgres.ExecTx(ctx, db, func(tx *sql.Tx) error {
		grant, err := svc.AuthorizeActionTx(ctx, tx, iam.Principal{UserID: ownerID}, proj.ID, ActionViewHistory, ProjectNoLock)
		if err != nil || grant.Role != "owner" || grant.Features.CompileTimeout != 240 || grant.ProjectName != "AuthorizeAction Test" {
			t.Fatalf("owner ActionViewHistory = %+v, err=%v", grant, err)
		}
		if _, err := AuthorizeActionTx(ctx, tx, proj.ID, readerID, ActionWriteReview, ProjectWriteLock); !errors.Is(err, ErrForbidden) {
			t.Fatalf("readOnly ActionWriteReview = %v, want ErrForbidden", err)
		}
		if _, err := AuthorizeActionTx(ctx, tx, proj.ID, legacyID, ActionViewReview, ProjectNoLock); !errors.Is(err, ErrNotFound) {
			t.Fatalf("legacy ActionViewReview = %v, want ErrNotFound", err)
		}
		if _, err := AuthorizeActionTx(ctx, tx, proj.ID, legacyID, ActionWriteChat, ProjectWriteLock); !errors.Is(err, ErrForbidden) {
			t.Fatalf("legacy ActionWriteChat = %v, want ErrForbidden", err)
		}
		if _, err := AuthorizeActionTx(ctx, tx, proj.ID, outsiderID, ActionCompile, ProjectNoLock); !errors.Is(err, ErrForbidden) {
			t.Fatalf("outsider ActionCompile = %v, want ErrForbidden", err)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// Soft-deleted project must return sql.ErrNoRows from FeaturesForProject.
	if _, err := db.ExecContext(ctx, `UPDATE syntrofic_tex.projects SET deleted_at = CURRENT_TIMESTAMP WHERE id = $1`, proj.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := FeaturesForProject(ctx, db, proj.ID, 180); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("soft-deleted FeaturesForProject = %v, want sql.ErrNoRows", err)
	}
}
