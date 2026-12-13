// Package notifications stores per-user in-app notifications and per-project notification preferences.
package notifications

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"maps"
	"slices"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

const maxListedNotifications = 100

var (
	ErrNotFound    = errors.New("not found")
	ErrInvalid     = errors.New("invalid notification request")
	ErrUnavailable = errors.New("notifications unavailable")
)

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

type Notification struct {
	ID          string         `json:"_id"`
	Key         string         `json:"key"`
	TemplateKey string         `json:"templateKey"`
	MessageOpts map[string]any `json:"messageOpts"`
	HideHTML    bool           `json:"hideHtml,omitempty"`
	HTML        string         `json:"html,omitempty"`
	Created     time.Time      `json:"created"`
}

type Service struct {
	db *sql.DB
}

func New(db *sql.DB) *Service {
	return &Service{db: db}
}

func DefaultProjectPreferences() map[string]bool {
	prefs := make(map[string]bool, len(projectPreferenceKeys))
	for _, key := range projectPreferenceKeys {
		prefs[key] = true
	}
	return prefs
}

func filterProjectPreferences(patch map[string]bool) map[string]bool {
	filtered := make(map[string]bool, len(patch))
	for _, key := range projectPreferenceKeys {
		if val, ok := patch[key]; ok {
			filtered[key] = val
		}
	}
	return filtered
}

func (s *Service) Create(ctx context.Context, userID, key, templateKey string, opts map[string]any) error {
	if s == nil || s.db == nil {
		return ErrUnavailable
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

func (s *Service) List(ctx context.Context, userID string) ([]Notification, error) {
	if s == nil || s.db == nil {
		return nil, ErrUnavailable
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

func (s *Service) Get(ctx context.Context, userID, id string) (Notification, error) {
	if s == nil || s.db == nil {
		return Notification{}, ErrUnavailable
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

func (s *Service) Dismiss(ctx context.Context, userID, id string) error {
	if s == nil || s.db == nil {
		return ErrUnavailable
	}
	if !kernel.ValidObjectID(userID) || !kernel.ValidObjectID(id) {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `
		DELETE FROM syntrofic_tex.notifications
		 WHERE user_id = $1 AND id = $2`, userID, id)
	return err
}

func (s *Service) ProjectPreferences(ctx context.Context, userID, projectID string) (map[string]bool, error) {
	if s.db == nil || !kernel.ValidObjectID(userID) || !kernel.ValidObjectID(projectID) {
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
	prefs := DefaultProjectPreferences()
	if len(stored) > 0 {
		var saved map[string]bool
		if err := json.Unmarshal(stored, &saved); err == nil {
			maps.Copy(prefs, filterProjectPreferences(saved))
		}
	}
	return prefs, nil
}

func (s *Service) SaveProjectPreferences(ctx context.Context, userID, projectID string, patch map[string]bool) error {
	filtered := filterProjectPreferences(patch)
	if len(filtered) == 0 {
		return ErrInvalid
	}
	if s.db == nil || !kernel.ValidObjectID(userID) || !kernel.ValidObjectID(projectID) {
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

type rowScanner interface {
	Scan(dest ...any) error
}

func scanNotification(row rowScanner) (Notification, error) {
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

func ValidPreferenceKey(key string) bool {
	return slices.Contains(projectPreferenceKeys, key)
}
