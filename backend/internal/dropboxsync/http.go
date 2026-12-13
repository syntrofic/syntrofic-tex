package dropboxsync

import (
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/accountfeatures"
	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

const settingsURL = "/user/settings?oauth-complete=dropbox#project-sync"

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /user/dropbox/oauth", s.session(s.startHTTP))
	mux.HandleFunc("GET "+callbackPath, s.session(s.callbackHTTP))
	mux.HandleFunc("GET /user/dropbox/status", s.session(s.statusHTTP))
	mux.HandleFunc("POST /user/dropbox/unlink", s.session(s.unlinkHTTP))
	mux.HandleFunc("GET /user/tpds/queues", s.session(s.queuesHTTP))
	mux.HandleFunc("GET /project/{projectID}/dropbox", s.session(s.folderHTTP))
	mux.HandleFunc("POST /project/{projectID}/dropbox/sync-now", s.session(s.syncHTTP))
	mux.HandleFunc("GET /dropbox/webhook", verifyWebhook)
	mux.HandleFunc("POST /dropbox/webhook", s.webhookHTTP)
}

// RegisterUnlinkOnly keeps the user unlink route available when Dropbox sync is disabled.
func RegisterUnlinkOnly(mux *http.ServeMux, db *sql.DB) {
	mux.HandleFunc("POST /user/dropbox/unlink", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		userID, ok := auth.UserID(r.Context())
		if !ok {
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		if _, err := db.ExecContext(r.Context(), `DELETE FROM syntrofic_tex.dropbox_accounts WHERE user_id=$1`, userID); err != nil {
			http.Error(w, "Dropbox is unavailable", http.StatusServiceUnavailable)
			return
		}
		actor, _ := auth.CurrentUser(r.Context())
		_ = postgres.RecordAudit(r.Context(), db, "user", userID, "unlink-dropbox", userID, actor.Email, auth.ClientIP(r), nil)
		w.WriteHeader(http.StatusNoContent)
	})
}

func (s *Service) session(handle func(http.ResponseWriter, *http.Request, string) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "private, no-store")
		userID, ok := auth.UserID(r.Context())
		if !ok {
			http.Error(w, "Authentication required", http.StatusUnauthorized)
			return
		}
		err := handle(w, r, userID)
		switch {
		case err == nil:
		case errors.Is(err, errState):
			http.Error(w, "Invalid Dropbox authorization state", http.StatusForbidden)
		case errors.Is(err, projects.ErrForbidden):
			http.Error(w, "Forbidden", http.StatusForbidden)
		case errors.Is(err, projects.ErrNotFound), errors.Is(err, errUnlinked):
			http.NotFound(w, r)
		default:
			slog.Warn("Dropbox request failed", "route", r.Pattern)
			http.Error(w, "Dropbox is unavailable", http.StatusServiceUnavailable)
		}
	}
}

func (s *Service) requireDropboxFeature(r *http.Request, userID string) error {
	eff, err := accountfeatures.ForUser(r.Context(), s.db, userID, accountfeatures.DefaultCompileTimeout)
	if err != nil {
		return err
	}
	if !eff.Dropbox {
		return projects.ErrForbidden
	}
	return nil
}

func (s *Service) startHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	if err := s.requireDropboxFeature(r, userID); err != nil {
		return err
	}
	ctx := r.Context()
	linked, err := s.Linked(ctx, userID)
	if err != nil {
		return err
	}
	if linked {
		http.Redirect(w, r, settingsURL, http.StatusSeeOther)
		return nil
	}
	names, err := s.duplicateNames(ctx, userID)
	if err != nil {
		return err
	}
	if len(names) != 0 {
		return s.redirectMessage(w, r, userID, "dropbox_duplicate_names_error", strings.Join(names, ", "), false)
	}
	redirect, err := s.authorize(ctx, userID, auth.CSRFToken(ctx))
	if err == nil {
		http.Redirect(w, r, redirect, http.StatusSeeOther)
	}
	return err
}

func (s *Service) callbackHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	if err := s.requireDropboxFeature(r, userID); err != nil {
		return err
	}
	ctx := r.Context()
	query := r.URL.Query()
	verifier, err := s.consumeFlow(ctx, userID, auth.CSRFToken(ctx), query.Get("state"))
	if err != nil {
		return err
	}
	if query.Get("error") != "" {
		http.Redirect(w, r, settingsURL, http.StatusSeeOther)
		return nil
	}
	switch err := s.link(ctx, userID, query.Get("code"), verifier); {
	case errors.Is(err, errConflict):
		return s.redirectMessage(w, r, userID, "dropbox_already_linked_error", "", false)
	case err != nil:
		return s.redirectMessage(w, r, userID, "generic_something_went_wrong", "", false)
	default:
		actor, _ := auth.CurrentUser(ctx)
		_ = postgres.RecordAudit(ctx, s.db, "user", userID, "link-dropbox", userID, actor.Email, auth.ClientIP(r), nil)
		return s.redirectMessage(w, r, userID, "dropbox_successfully_linked_description", "", true)
	}
}

func (s *Service) redirectMessage(w http.ResponseWriter, r *http.Request, userID, key, detail string, success bool) error {
	if err := s.setFlash(r.Context(), userID, key, detail, success); err != nil {
		return err
	}
	http.Redirect(w, r, settingsURL, http.StatusSeeOther)
	return nil
}

func (s *Service) statusHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	linked, err := s.Linked(r.Context(), userID)
	if err == nil {
		writeJSON(w, linked)
	}
	return err
}

func (s *Service) unlinkHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	if err := s.unlink(r.Context(), userID); err != nil {
		return err
	}
	actor, _ := auth.CurrentUser(r.Context())
	_ = postgres.RecordAudit(r.Context(), s.db, "user", userID, "unlink-dropbox", userID, actor.Email, auth.ClientIP(r), nil)
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) folderHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	projectID := r.PathValue("projectID")
	project, err := s.project(r.Context(), userID, projectID)
	if err != nil {
		return err
	}
	name := project.Name
	err = s.db.QueryRowContext(r.Context(), `
		SELECT folder_name FROM syntrofic_tex.dropbox_projects WHERE user_id=$1 AND project_id=$2`, userID, projectID).Scan(&name)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	writeJSON(w, map[string]string{"dropboxFolderName": name})
	return nil
}

func (s *Service) syncHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	if err := s.requireDropboxFeature(r, userID); err != nil {
		return err
	}
	projectID, ctx := r.PathValue("projectID"), r.Context()
	if _, err := s.project(ctx, userID, projectID); err != nil {
		return err
	}
	linked, err := s.Linked(ctx, userID)
	if err != nil {
		return err
	}
	if !linked {
		return errUnlinked
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var accepted string
	err = tx.QueryRowContext(ctx, `
		INSERT INTO syntrofic_tex.dropbox_manual_sync (user_id,project_id,next_allowed_at)
		VALUES ($1,$2,now()+interval '1 minute')
		ON CONFLICT (user_id,project_id) DO UPDATE SET next_allowed_at=excluded.next_allowed_at
		 WHERE dropbox_manual_sync.next_allowed_at<=now()
		RETURNING project_id`, userID, projectID).Scan(&accepted)
	if errors.Is(err, sql.ErrNoRows) {
		w.Header().Set("Retry-After", "60")
		http.Error(w, "Manual syncing is limited to one per minute", http.StatusTooManyRequests)
		return nil
	}
	if err != nil {
		return err
	}
	if err := enqueueUser(ctx, tx, userID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Service) queuesHTTP(w http.ResponseWriter, r *http.Request, userID string) error {
	var pending, running, failed bool
	err := s.db.QueryRowContext(r.Context(), `
		SELECT pending,running_until IS NOT NULL,failed FROM syntrofic_tex.dropbox_jobs WHERE user_id=$1`, userID).
		Scan(&pending, &running, &failed)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if failed {
		return errRemote
	}
	count := 0
	if pending || running {
		count = 1
	}
	writeJSON(w, map[string]int{"tpdsToWeb": count, "webToTpds": count})
	return nil
}

func verifyWebhook(w http.ResponseWriter, r *http.Request) {
	challenge := r.URL.Query().Get("challenge")
	if challenge == "" || len(challenge) > 4096 {
		http.Error(w, "Invalid challenge", http.StatusBadRequest)
		return
	}
	for i := 0; i < len(challenge); i++ {
		if challenge[i] < 0x20 || challenge[i] > 0x7e {
			http.Error(w, "Invalid challenge", http.StatusBadRequest)
			return
		}
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	_, _ = io.WriteString(w, challenge)
}

func (s *Service) webhookHTTP(w http.ResponseWriter, r *http.Request) {
	payload, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 256<<10))
	signature, signatureErr := hex.DecodeString(r.Header.Get("X-Dropbox-Signature"))
	mac := hmac.New(sha256.New, []byte(s.provider.secret))
	_, _ = mac.Write(payload)
	if err != nil || signatureErr != nil || !hmac.Equal(signature, mac.Sum(nil)) {
		http.Error(w, "Invalid Dropbox webhook", http.StatusForbidden)
		return
	}
	var notification struct {
		List *struct {
			Accounts []string `json:"accounts"`
		} `json:"list_folder"`
	}
	if json.Unmarshal(payload, &notification) != nil || notification.List == nil ||
		notification.List.Accounts == nil || len(notification.List.Accounts) > 1000 {
		http.Error(w, "Invalid Dropbox webhook", http.StatusBadRequest)
		return
	}
	_, err = s.db.ExecContext(r.Context(), `
		UPDATE syntrofic_tex.dropbox_jobs j
		   SET generation=generation+1,pending=true,failed=false,next_run=now()
		  FROM syntrofic_tex.dropbox_accounts a
		 WHERE a.user_id=j.user_id AND a.account_id=ANY($1::text[])`, notification.List.Accounts)
	if err != nil {
		http.Error(w, "Dropbox queue unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func writeJSON(w http.ResponseWriter, value any) {
	_ = httpapp.WriteJSON(w, http.StatusOK, value)
}
