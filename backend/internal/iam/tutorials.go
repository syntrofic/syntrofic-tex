package iam

import (
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"time"
)

var tutorialKeys = strings.Fields(`
react-history-buttons-tutorial writefull-integration writefull-oauth-promotion bib-file-tpr-prompt
ai-error-assistant-consent workbench-consent workbench-consent-release history-restore-promo
us-gov-banner us-gov-banner-fedramp editor-popup-ux-survey-03-2026 wf-features-moved review-mode
new-error-logs-promo try-redesign-again-nudge-promo write-and-cite-nudge-in-linked-file
ide-redesign-new-survey-promo ide-redesign-beta-intro ide-redesign-labs-user-beta-promo
rolling-compile-image-changed groups-enterprise-banner groups-enterprise-banner-repeat
new-editor-opt-in new-editor-intro new-editor-intro-2 workbench-rail-popover themed-dashboard-intro
dimensions-consent dimensions-rail-popover library-new-badge
`)

func TutorialKeys() []string { return slices.Clone(tutorialKeys) }

func (s *PreferencesService) updateTutorial(completed bool) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, r *http.Request, user string) {
		key := r.PathValue("tutorialKey")
		if !slices.Contains(tutorialKeys, key) {
			http.NotFound(w, r)
			return
		}
		var until *time.Time
		if !completed {
			var input struct {
				PostponedUntil *time.Time `json:"postponedUntil"`
			}
			if err := decodeBody(w, r, 1024, &input); err != nil && !errors.Is(err, io.EOF) {
				http.Error(w, "invalid tutorial date", http.StatusBadRequest)
				return
			}
			until = input.PostponedUntil
		}
		_, err := s.db.ExecContext(r.Context(), `
			INSERT INTO syntrofic_tex.user_tutorials (user_id,tutorial_key,completed,postponed_until)
			VALUES ($1,$2,$3,CASE WHEN $3 THEN NULL ELSE coalesce($4,now()+interval '24 hours') END)
			ON CONFLICT (user_id,tutorial_key) DO UPDATE
			SET completed=excluded.completed, postponed_until=excluded.postponed_until`, user, key, completed, until)
		if err != nil {
			http.Error(w, "tutorial settings unavailable", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}
}
