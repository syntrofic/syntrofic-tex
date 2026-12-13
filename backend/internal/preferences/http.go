package preferences

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/httpapp"
)

const (
	maxWordBytes           = 256
	maxReferenceGroupCount = 500
)

func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /user/personal_info", authenticated(s.personalInfo))
	mux.HandleFunc("POST /user/settings", authenticated(s.update))
	mux.HandleFunc("POST /user/settings/locale", authenticated(s.updateLocaleForm))
	mux.HandleFunc("POST /spelling/learn", authenticated(s.learn))
	mux.HandleFunc("POST /spelling/unlearn", authenticated(s.unlearn))
	mux.HandleFunc("POST /tutorial/{tutorialKey}/complete", authenticated(s.updateTutorial(true)))
	mux.HandleFunc("POST /tutorial/{tutorialKey}/postpone", authenticated(s.updateTutorial(false)))
}

func (s *Service) personalInfo(w http.ResponseWriter, r *http.Request, _ string) {
	user, _ := auth.CurrentUser(r.Context())
	_ = httpapp.WriteJSON(w, http.StatusOK, map[string]string{
		"id":         user.ID,
		"email":      user.Email,
		"first_name": user.FirstName,
		"last_name":  user.LastName,
	})
}

func (s *Service) updateLocaleForm(w http.ResponseWriter, r *http.Request, user string) {
	r.Body = http.MaxBytesReader(w, r.Body, 8<<10)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid locale form", http.StatusBadRequest)
		return
	}
	locale := r.PostForm.Get("locale")
	if !SupportedLocale(locale) {
		http.Error(w, "unsupported locale", http.StatusBadRequest)
		return
	}
	if err := s.store(r.Context(), user, nil, &locale); err != nil {
		http.Error(w, "user settings are unavailable", http.StatusServiceUnavailable)
		return
	}
	next := r.PostForm.Get("return")
	parsed, err := url.ParseRequestURI(next)
	if err != nil || len(next) > 2048 || parsed.Host != "" || parsed.IsAbs() ||
		!strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") ||
		strings.Contains(parsed.Path, "\\") {
		next = "/user/settings"
	}
	http.Redirect(w, r, next, http.StatusSeeOther)
}

func authenticated(serve func(http.ResponseWriter, *http.Request, string)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		user, ok := auth.UserID(r.Context())
		if !ok {
			http.Error(w, "authentication required", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Cache-Control", "private, no-store")
		serve(w, r, user)
	}
}

func (s *Service) update(w http.ResponseWriter, r *http.Request, user string) {
	var patch settings
	if err := decodeBody(w, r, 128<<10, &patch); err != nil || patch == nil {
		http.Error(w, "invalid user settings", http.StatusBadRequest)
		return
	}
	var locale *string
	for name, value := range patch {
		switch name {
		case "first_name", "last_name", "email", "role", "institution":
			http.Error(w, "account details are managed by the identity provider", http.StatusForbidden)
			return
		case "locale":
			var language string
			if bytes.Equal(value, []byte("null")) || json.Unmarshal(value, &language) != nil ||
				(language != "" && !SupportedLocale(language)) {
				http.Error(w, "unsupported locale", http.StatusBadRequest)
				return
			}
			locale = &language
			delete(patch, name)
		default:
			if !ValidSetting(name, value) {
				http.Error(w, "invalid user settings", http.StatusBadRequest)
				return
			}
		}
	}
	if len(patch) != 0 || locale != nil {
		if err := s.store(r.Context(), user, patch, locale); err != nil {
			http.Error(w, "user settings are unavailable", http.StatusServiceUnavailable)
			return
		}
	}
	w.WriteHeader(http.StatusOK)
}

func (s *Service) learn(w http.ResponseWriter, r *http.Request, user string) {
	s.setWord(w, r, user, true)
}

func (s *Service) unlearn(w http.ResponseWriter, r *http.Request, user string) {
	s.setWord(w, r, user, false)
}

func (s *Service) setWord(w http.ResponseWriter, r *http.Request, user string, learn bool) {
	var input struct {
		Word string `json:"word"`
	}
	if err := decodeBody(w, r, maxWordBytes+1024, &input); err != nil ||
		input.Word == "" || strings.ContainsRune(input.Word, 0) || len(input.Word) > maxWordBytes {
		http.Error(w, "invalid dictionary entry", http.StatusBadRequest)
		return
	}
	err := s.storeWord(r.Context(), user, input.Word, learn)
	switch {
	case err == nil:
		w.WriteHeader(http.StatusNoContent)
	case errors.Is(err, errDictionaryLimit):
		http.Error(w, "Max dictionary size reached", http.StatusBadRequest)
	default:
		http.Error(w, "dictionary is unavailable", http.StatusServiceUnavailable)
	}
}

func decodeBody(w http.ResponseWriter, r *http.Request, maxSize int64, output any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxSize)
	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(output); err != nil {
		return err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return errors.New("trailing JSON data")
	}
	return nil
}

var codePattern = regexp.MustCompile(`^[a-zA-Z0-9_@-]{0,80}$`)

// SupportedLocale is shared by HTTP validation and the localized template loader.
func SupportedLocale(locale string) bool {
	return slices.Contains([]string{
		"cs", "da", "de", "en", "es", "fi", "fr", "it", "ja",
		"ko", "nl", "no", "pl", "pt", "ru", "sv", "tr", "zh-CN",
	}, locale)
}

func ValidSetting(name string, value json.RawMessage) bool {
	if bytes.Equal(value, []byte("null")) {
		return false
	}
	switch name {
	case "autoComplete", "autoPairDelimiters", "syntaxValidation", "previewTabs",
		"mathPreview", "breadcrumbs", "editorTabs", "nonBlinkingCursor", "darkModePdf", "floatingMenu":
		var enabled bool
		return json.Unmarshal(value, &enabled) == nil
	case "fontSize":
		var size float64
		return json.Unmarshal(value, &size) == nil && size >= 1 && size <= 128
	case "zotero", "mendeley", "papers":
		return validReferenceProvider(value)
	}
	var input string
	if json.Unmarshal(value, &input) != nil {
		return false
	}
	switch name {
	case "overallTheme":
		return input == "" || input == "light-" || input == "system"
	case "mode":
		return slices.Contains([]string{"none", "default", "vim", "emacs"}, input)
	case "editorTheme", "editorLightTheme", "editorDarkTheme", "spellCheckLanguage":
		return codePattern.MatchString(input)
	case "pdfViewer":
		return input == "pdfjs" || input == "native"
	case "fontFamily":
		return slices.Contains([]string{"monaco", "lucida", "opendyslexicmono"}, input)
	case "lineHeight":
		return slices.Contains([]string{"compact", "normal", "wide"}, input)
	case "referencesSearchMode":
		return input == "advanced" || input == "simple"
	default:
		return false
	}
}

func isReferenceProvider(name string) bool {
	return name == "zotero" || name == "mendeley" || name == "papers"
}

func validReferenceProvider(value json.RawMessage) bool {
	var rawFields map[string]json.RawMessage
	if err := json.Unmarshal(value, &rawFields); err != nil || rawFields == nil {
		return false
	}
	for _, fieldVal := range rawFields {
		if bytes.Equal(bytes.TrimSpace(fieldVal), []byte("null")) {
			return false
		}
	}
	decoder := json.NewDecoder(bytes.NewReader(value))
	decoder.DisallowUnknownFields()
	var provider struct {
		Enabled                *bool `json:"enabled"`
		DisablePersonalLibrary *bool `json:"disablePersonalLibrary"`
		Groups                 []struct {
			ID string `json:"id"`
		} `json:"groups"`
	}
	if err := decoder.Decode(&provider); err != nil || decoder.Decode(new(any)) != io.EOF {
		return false
	}
	if len(provider.Groups) > maxReferenceGroupCount {
		return false
	}
	for _, group := range provider.Groups {
		if len(group.ID) == 0 || len(group.ID) > 256 || strings.ContainsRune(group.ID, 0) {
			return false
		}
	}
	return true
}
