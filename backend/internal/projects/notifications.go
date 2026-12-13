package projects

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/iam"
	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

const maxListedNotifications = 100

// ErrNotificationsUnavailable indicates the notifications database is unconfigured.
var ErrNotificationsUnavailable = errors.New("notifications unavailable")

var projectPreferenceKeys = []string{
	"commentCreatedOnProject",
	"commentCreatedOnParticipatingThread",
	"commentCreatedOnAuthoredThread",
	"commentResolvedOnAuthoredThread",
	"commentResolvedOnParticipatingThread",
	"commentReopenedOnAuthoredThread",
	"commentReopenedOnParticipatingThread",
	"trackChangesCreatedOnProject",
	"trackChangesAcceptedOnAuthoredChange",
	"trackChangesRejectedOnAuthoredChange",
}

// Notification represents a persistent per-user inbox notification.
type Notification struct {
	ID          string         `json:"_id"`
	Key         string         `json:"key"`
	TemplateKey string         `json:"templateKey"`
	MessageOpts map[string]any `json:"messageOpts"`
	HideHTML    bool           `json:"hideHtml,omitempty"`
	HTML        string         `json:"html,omitempty"`
	Created     time.Time      `json:"created"`
}

// DefaultProjectNotificationPreferences returns all supported per-project notification toggles enabled.
func DefaultProjectNotificationPreferences() map[string]bool {
	prefs := make(map[string]bool, len(projectPreferenceKeys))
	for _, key := range projectPreferenceKeys {
		prefs[key] = true
	}
	return prefs
}

func filterProjectNotificationPreferences(patch map[string]bool) map[string]bool {
	filtered := make(map[string]bool, len(patch))
	for _, key := range projectPreferenceKeys {
		if val, ok := patch[key]; ok {
			filtered[key] = val
		}
	}
	return filtered
}

// ValidNotificationPreferenceKey reports whether key is a recognized per-project notification setting.
func ValidNotificationPreferenceKey(key string) bool {
	return slices.Contains(projectPreferenceKeys, key)
}

// CreateNotification upserts an in-app notification for userID keyed by key.
func (s *Service) CreateNotification(ctx context.Context, userID, key, templateKey string, opts map[string]any) error {
	if s == nil || s.db == nil {
		return ErrNotificationsUnavailable
	}
	if !kernel.ValidObjectID(userID) || key == "" || templateKey == "" {
		return ErrInvalid
	}
	if opts == nil {
		opts = map[string]any{}
	}
	encoded, err := json.Marshal(opts)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.notifications (id, user_id, key, template_key, message_opts)
		VALUES ($1, $2, $3, $4, $5::jsonb)
		ON CONFLICT (user_id, key) DO UPDATE SET
			template_key = EXCLUDED.template_key,
			message_opts = EXCLUDED.message_opts,
			hide_html = false,
			created_at = CURRENT_TIMESTAMP`,
		kernel.NewObjectID(), userID, key, templateKey, string(encoded))
	return err
}

// ListNotifications returns the latest in-app notifications for userID.
func (s *Service) ListNotifications(ctx context.Context, userID string) ([]Notification, error) {
	if s == nil || s.db == nil {
		return nil, ErrNotificationsUnavailable
	}
	if !kernel.ValidObjectID(userID) {
		return []Notification{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT id, key, template_key, message_opts, hide_html, created_at
		  FROM syntrofic_tex.notifications
		 WHERE user_id = $1
		 ORDER BY created_at DESC, id DESC
		 LIMIT $2`, userID, maxListedNotifications)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	list := []Notification{}
	for rows.Next() {
		item, err := scanNotification(rows)
		if err != nil {
			return nil, err
		}
		list = append(list, item)
	}
	return list, rows.Err()
}

// GetNotification fetches a single notification owned by userID.
func (s *Service) GetNotification(ctx context.Context, userID, id string) (Notification, error) {
	if s == nil || s.db == nil {
		return Notification{}, ErrNotificationsUnavailable
	}
	if !kernel.ValidObjectID(userID) || !kernel.ValidObjectID(id) {
		return Notification{}, ErrNotFound
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT id, key, template_key, message_opts, hide_html, created_at
		  FROM syntrofic_tex.notifications
		 WHERE user_id = $1 AND id = $2`, userID, id)
	item, err := scanNotification(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Notification{}, ErrNotFound
	}
	return item, err
}

// DismissNotification deletes an in-app notification owned by userID.
func (s *Service) DismissNotification(ctx context.Context, userID, id string) error {
	if s == nil || s.db == nil {
		return ErrNotificationsUnavailable
	}
	if !kernel.ValidObjectID(userID) || !kernel.ValidObjectID(id) {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.notifications
		 WHERE user_id = $1 AND id = $2`, userID, id)
	return err
}

// ProjectNotificationPreferences loads userID's effective notification toggles for projectID.
func (s *Service) ProjectNotificationPreferences(ctx context.Context, userID, projectID string) (map[string]bool, error) {
	if s == nil || s.db == nil || !kernel.ValidObjectID(userID) || !kernel.ValidObjectID(projectID) {
		return nil, ErrNotFound
	}
	var member bool
	var stored []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT syntrofic_tex.project_membership_active($2, $1),
		       coalesce((SELECT preferences FROM syntrofic_tex.project_notification_preferences
		                 WHERE user_id = $1 AND project_id = $2), '{}'::jsonb)`,
		userID, projectID).Scan(&member, &stored)
	if err != nil {
		return nil, err
	}
	if !member {
		return nil, ErrNotFound
	}
	prefs := DefaultProjectNotificationPreferences()
	if len(stored) > 0 {
		var saved map[string]bool
		if err := json.Unmarshal(stored, &saved); err == nil {
			maps.Copy(prefs, filterProjectNotificationPreferences(saved))
		}
	}
	return prefs, nil
}

// SaveProjectNotificationPreferences persists updates to userID's notification toggles for projectID.
func (s *Service) SaveProjectNotificationPreferences(ctx context.Context, userID, projectID string, patch map[string]bool) error {
	filtered := filterProjectNotificationPreferences(patch)
	if len(filtered) == 0 {
		return ErrInvalid
	}
	if s == nil || s.db == nil || !kernel.ValidObjectID(userID) || !kernel.ValidObjectID(projectID) {
		return ErrNotFound
	}
	var member bool
	if err := s.db.QueryRowContext(ctx, `
		SELECT syntrofic_tex.project_membership_active($2, $1)`, userID, projectID).Scan(&member); err != nil {
		return err
	}
	if !member {
		return ErrNotFound
	}
	encoded, err := json.Marshal(filtered)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.project_notification_preferences (user_id, project_id, preferences)
		VALUES ($1, $2, $3::jsonb)
		ON CONFLICT (user_id, project_id) DO UPDATE SET
			preferences = syntrofic_tex.project_notification_preferences.preferences || EXCLUDED.preferences,
			updated_at = CURRENT_TIMESTAMP`,
		userID, projectID, string(encoded))
	return err
}

func (s *Service) registerNotificationRoutes(mux *http.ServeMux, userID func(*http.Request) (string, bool)) {
	resolveUser := userID
	if resolveUser == nil {
		resolveUser = func(r *http.Request) (string, bool) {
			return iam.UserID(r.Context())
		}
	}
	requireUser := func(handle func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "private, no-store")
			uid, ok := resolveUser(r)
			if !ok || !kernel.ValidObjectID(uid) {
				http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
				return
			}
			handle(w, r, uid)
		}
	}
	mux.HandleFunc("GET /notifications", requireUser(s.listNotificationsHTTP))
	mux.HandleFunc("GET /notifications/{notificationID}", requireUser(s.getNotificationHTTP))
	mux.HandleFunc("DELETE /notifications/{notificationID}", requireUser(s.dismissNotificationHTTP))
	mux.HandleFunc("GET /notifications/preferences/project/{projectID}", requireUser(s.getProjectNotificationPrefsHTTP))
	mux.HandleFunc("POST /notifications/preferences/project/{projectID}", requireUser(s.saveProjectNotificationPrefsHTTP))
}

func (s *Service) listNotificationsHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	items, err := s.ListNotifications(r.Context(), userID)
	if err != nil {
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}
	_ = httpapp.WriteJSON(w, http.StatusOK, items)
}

func (s *Service) getNotificationHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	item, err := s.GetNotification(r.Context(), userID, r.PathValue("notificationID"))
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}
	_ = httpapp.WriteJSON(w, http.StatusOK, item)
}

func (s *Service) dismissNotificationHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	if err := s.DismissNotification(r.Context(), userID, r.PathValue("notificationID")); err != nil {
		http.Error(w, "notifications unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Service) getProjectNotificationPrefsHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	prefs, err := s.ProjectNotificationPreferences(r.Context(), userID, r.PathValue("projectID"))
	if errors.Is(err, ErrNotFound) {
		http.NotFound(w, r)
		return
	}
	if err != nil {
		http.Error(w, "notification preferences unavailable", http.StatusServiceUnavailable)
		return
	}
	_ = httpapp.WriteJSON(w, http.StatusOK, prefs)
}

func (s *Service) saveProjectNotificationPrefsHTTP(w http.ResponseWriter, r *http.Request, userID string) {
	var body map[string]bool
	if err := httpapp.ReadJSON(w, r, 4096, &body); err != nil || len(body) == 0 {
		http.Error(w, "invalid notification preferences", http.StatusBadRequest)
		return
	}
	err := s.SaveProjectNotificationPreferences(r.Context(), userID, r.PathValue("projectID"), body)
	switch {
	case errors.Is(err, ErrNotFound):
		http.NotFound(w, r)
	case errors.Is(err, ErrInvalid):
		http.Error(w, "invalid notification preferences", http.StatusBadRequest)
	case err != nil:
		http.Error(w, "notification preferences unavailable", http.StatusServiceUnavailable)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

type notificationRowScanner interface {
	Scan(dest ...any) error
}

func scanNotification(row notificationRowScanner) (Notification, error) {
	var item Notification
	var rawOpts []byte
	if err := row.Scan(&item.ID, &item.Key, &item.TemplateKey, &rawOpts, &item.HideHTML, &item.Created); err != nil {
		return Notification{}, err
	}
	item.MessageOpts = map[string]any{}
	if len(rawOpts) > 0 {
		if err := json.Unmarshal(rawOpts, &item.MessageOpts); err != nil {
			return Notification{}, err
		}
		if item.MessageOpts == nil {
			item.MessageOpts = map[string]any{}
		}
	}
	if !item.HideHTML {
		item.HTML = renderNotificationHTML(item.TemplateKey, item.MessageOpts)
	}
	return item, nil
}

func renderNotificationHTML(templateKey string, opts map[string]any) string {
	optString := func(k string) string {
		if opts == nil {
			return ""
		}
		if v, ok := opts[k]; ok && v != nil {
			return html.EscapeString(fmt.Sprint(v))
		}
		return ""
	}
	switch templateKey {
	case "notification_project_invite":
		project := optString("projectName")
		inviter := optString("userName")
		switch {
		case inviter != "" && project != "":
			return fmt.Sprintf("<strong>%s</strong> invited you to collaborate on <strong>%s</strong>.", inviter, project)
		case project != "":
			return fmt.Sprintf("You have been invited to collaborate on <strong>%s</strong>.", project)
		default:
			return "You have a new project collaboration invitation."
		}
	case "dropbox_unlinked_error":
		return "Your Dropbox account authorization was revoked or expired and has been unlinked. Re-link Dropbox in Account Settings to resume synchronization."
	case "dropbox_files_conflict":
		if project := optString("projectName"); project != "" {
			return fmt.Sprintf("Dropbox synchronization paused for <strong>%s</strong> because files changed in both Dropbox and the project.", project)
		}
		return "Dropbox synchronization encountered a file conflict. Review your project and Dropbox folder."
	default:
		if msg := optString("message"); msg != "" {
			return msg
		}
		return html.EscapeString(templateKey)
	}
}
