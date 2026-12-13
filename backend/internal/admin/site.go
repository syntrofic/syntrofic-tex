package admin

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"io"
	"math"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
	"github.com/syntrofic/syntrofic-tex/backend/internal/siteops"
)

const maxSiteFormBytes = 64 << 10
const maxDisconnectMillis = 2147483647

type SiteView struct {
	Messages     []siteops.Message
	SocketGroups []httpapp.ConnGroup
}

func (s *Service) SitePage(ctx context.Context) (SiteView, error) {
	if _, err := s.requireAdmin(ctx); err != nil {
		return SiteView{}, err
	}
	if s.config.SiteOperations == nil {
		return SiteView{}, ErrNotFound
	}
	messages, err := s.config.SiteOperations.Messages(ctx)
	if err != nil {
		return SiteView{}, err
	}
	view := SiteView{Messages: messages}
	if s.config.SocketGroups != nil {
		view.SocketGroups = s.config.SocketGroups()
	}
	return view, nil
}

func (s *Service) registerSiteForms(mux *http.ServeMux) {
	mux.HandleFunc("POST /admin/messages", s.siteForm("system-messages", s.postAnnouncement))
	mux.HandleFunc("POST /admin/messages/clear", s.siteForm("system-messages", s.clearAnnouncements))
	mux.HandleFunc("POST /admin/closeEditor", s.siteForm("open-close-editor", s.closeEditor))
	mux.HandleFunc("POST /admin/openEditor", s.siteForm("open-close-editor", s.openEditor))
	mux.HandleFunc("POST /admin/disconnectAllUsers", s.siteForm("open-close-editor", s.disconnectEditors))
}

func (s *Service) siteForm(anchor string, change func(*http.Request, auth.User) error) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Referrer-Policy", "no-referrer")
		actor, err := s.requireAdmin(r.Context())
		if err != nil {
			writeAdminError(w, err)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxSiteFormBytes)
		if siteFormType(r) == "application/x-www-form-urlencoded" {
			if err := r.ParseForm(); err != nil {
				writeAdminError(w, errBadRequest)
				return
			}
		}
		tokens := r.Header.Values("X-CSRF-Token")
		if len(tokens) == 0 {
			tokens = r.PostForm["_csrf"]
		}
		expected := auth.CSRFToken(r.Context())
		if expected == "" || len(tokens) != 1 || subtle.ConstantTimeCompare([]byte(expected), []byte(tokens[0])) != 1 {
			writeAdminError(w, ErrForbidden)
			return
		}
		if err := change(r, actor); err != nil {
			writeAdminError(w, err)
			return
		}
		http.Redirect(w, r, "/admin#"+anchor, http.StatusFound)
	}
}

func siteFormType(r *http.Request) string {
	mediaType, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return mediaType
}

func (s *Service) updateSite(ctx context.Context, actor auth.User, operation string, change func(*sql.Tx) (any, error)) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	info, err := change(tx)
	if err != nil {
		return err
	}
	if err := auditAction(ctx, tx, actor, "user", actor.ID, operation, info); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Service) postAnnouncement(r *http.Request, actor auth.User) error {
	var content *string
	switch siteFormType(r) {
	case "application/json":
		var body struct {
			Content *string `json:"content"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil || body.Content == nil || decoder.Decode(new(any)) != io.EOF {
			return errBadRequest
		}
		content = body.Content
	case "application/x-www-form-urlencoded":
		if values := r.PostForm["content"]; len(values) == 1 {
			content = &values[0]
		}
	default:
		return errBadRequest
	}
	if content == nil || strings.TrimSpace(*content) == "" || len(*content) > 16384 || strings.ContainsRune(*content, 0) || !utf8.ValidString(*content) {
		return errBadRequest
	}
	return s.updateSite(r.Context(), actor, "post-system-message", func(tx *sql.Tx) (any, error) {
		message, err := siteops.PublishMessage(r.Context(), tx, *content)
		return map[string]string{"messageId": message.ID}, err
	})
}

func (s *Service) clearAnnouncements(r *http.Request, actor auth.User) error {
	return s.updateSite(r.Context(), actor, "clear-system-messages", func(tx *sql.Tx) (any, error) {
		count, err := siteops.ClearMessages(r.Context(), tx)
		return map[string]int64{"count": count}, err
	})
}

func (s *Service) closeEditor(r *http.Request, actor auth.User) error {
	var open bool
	switch siteFormType(r) {
	case "application/json":
		var body *struct {
			Open json.RawMessage `json:"isOpen"`
		}
		decoder := json.NewDecoder(r.Body)
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&body); err != nil || body == nil || decoder.Decode(new(any)) != io.EOF {
			return errBadRequest
		}
		switch string(body.Open) {
		case "true":
			open = true
		case "", "false":
		default:
			return errBadRequest
		}
	case "application/x-www-form-urlencoded":
		for key, values := range r.PostForm {
			if key == "_csrf" {
				continue
			}
			if key != "isOpen" || len(values) != 1 || (values[0] != "true" && values[0] != "false") {
				return errBadRequest
			}
			open = values[0] == "true"
		}
	default:
		if r.Body != nil {
			var extra [1]byte
			if n, _ := r.Body.Read(extra[:]); n > 0 {
				return errBadRequest
			}
		}
	}
	return s.setEditor(r.Context(), actor, open)
}

func (s *Service) openEditor(r *http.Request, actor auth.User) error {
	return s.setEditor(r.Context(), actor, true)
}

func (s *Service) setEditor(ctx context.Context, actor auth.User, open bool) error {
	operation := "close-editor"
	if open {
		operation = "open-editor"
	}
	return s.updateSite(ctx, actor, operation, func(tx *sql.Tx) (any, error) {
		return nil, siteops.SetEditorOpen(ctx, tx, open)
	})
}

func (s *Service) disconnectEditors(r *http.Request, actor auth.User) error {
	query := r.URL.Query()
	delay := 10 * time.Second
	if values := query["delay"]; len(values) != 0 {
		if len(values) != 1 {
			return errBadRequest
		}
		if raw := strings.TrimSpace(values[0]); raw != "" {
			seconds, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds > maxDisconnectMillis/1000.0 {
				return errBadRequest
			}
			if seconds > 0 {
				delay = max(time.Millisecond, time.Duration(seconds*1000)*time.Millisecond)
			}
		}
	}
	var command siteops.Disconnect
	err := s.updateSite(r.Context(), actor, "disconnect-editors", func(tx *sql.Tx) (any, error) {
		var err error
		command, err = siteops.RequestDisconnect(r.Context(), tx, delay)
		return map[string]int64{"generation": command.Generation, "delayMs": delay.Milliseconds()}, err
	})
	if err == nil && s.config.DisconnectEditors != nil {
		s.config.DisconnectEditors()
	}
	return err
}
