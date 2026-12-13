package preferences

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestValidSettingAndThemes(t *testing.T) {
	def := Default()
	if def.InitialTheme() != "system" {
		t.Fatalf("default InitialTheme = %q, want system", def.InitialTheme())
	}
	def.Settings["overallTheme"] = json.RawMessage(`""`)
	if def.InitialTheme() != "dark" {
		t.Fatalf("dark InitialTheme = %q", def.InitialTheme())
	}
	def.Settings["overallTheme"] = json.RawMessage(`"light-"`)
	if def.InitialTheme() != "light" {
		t.Fatalf("light InitialTheme = %q", def.InitialTheme())
	}

	for _, okCase := range []struct {
		name string
		raw  string
	}{
		{"autoComplete", `true`},
		{"fontSize", `14`},
		{"mode", `"vim"`},
		{"pdfViewer", `"pdfjs"`},
		{"fontFamily", `"monaco"`},
		{"lineHeight", `"compact"`},
		{"referencesSearchMode", `"simple"`},
		{"spellCheckLanguage", `"en_US"`},
		{"zotero", `{"enabled":true,"groups":[{"id":"g1"}]}`},
	} {
		if !ValidSetting(okCase.name, json.RawMessage(okCase.raw)) {
			t.Fatalf("ValidSetting(%q, %s) = false, want true", okCase.name, okCase.raw)
		}
	}

	for _, badCase := range []struct {
		name string
		raw  string
	}{
		{"autoComplete", `null`},
		{"fontSize", `0`},
		{"fontSize", `200`},
		{"mode", `"nano"`},
		{"unknown", `"value"`},
		{"zotero", `{"enabled":null}`},
		{"zotero", `{"groups":null}`},
		{"zotero", `{"groups":[{"id":""}]}`},
		{"zotero", `{"extra":true}`},
	} {
		if ValidSetting(badCase.name, json.RawMessage(badCase.raw)) {
			t.Fatalf("ValidSetting(%q, %s) = true, want false", badCase.name, badCase.raw)
		}
	}

	if !SupportedLocale("zh-CN") || SupportedLocale("invalid-locale") {
		t.Fatal("unexpected SupportedLocale behavior")
	}
	if len(TutorialKeys()) == 0 {
		t.Fatal("expected non-empty TutorialKeys")
	}
}

func TestPreferencesHTTPWithPostgreSQL(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for preferences PostgreSQL test")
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

	var rawID [12]byte
	_, _ = rand.Read(rawID[:])
	userID := hex.EncodeToString(rawID[:])
	if _, err := db.ExecContext(ctx, `INSERT INTO syntrofic_tex.users (id, issuer, subject, email, first_name, last_name) VALUES ($1, 'prefs-test', $1, 'ada@example.test', 'Ada', 'Lovelace')`, userID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM syntrofic_tex.users WHERE id = $1`, userID)
	}()

	// Create an auth session via DB + auth.Service.Middleware? No, let's test unauthenticated 401 on mux
	// and call handler methods directly (plus full Middleware via DB session!).
	svc := New(db)
	mux := http.NewServeMux()
	svc.Register(mux)

	unauthRec := httptest.NewRecorder()
	mux.ServeHTTP(unauthRec, httptest.NewRequest(http.MethodGet, "/user/personal_info", nil))
	if unauthRec.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated /user/personal_info = %d, want 401", unauthRec.Code)
	}

	// Verify POST /user/settings
	updateReq := httptest.NewRequest(http.MethodPost, "/user/settings", strings.NewReader(`{"mode":"vim","locale":"zh-CN","zotero":{"enabled":true}}`))
	updateRec := httptest.NewRecorder()
	svc.update(updateRec, updateReq, userID)
	if updateRec.Code != http.StatusOK {
		t.Fatalf("POST /user/settings = %d %s", updateRec.Code, updateRec.Body.String())
	}

	// Managed identity fields return 403
	forbiddenReq := httptest.NewRequest(http.MethodPost, "/user/settings", strings.NewReader(`{"email":"new@example.test"}`))
	forbiddenRec := httptest.NewRecorder()
	svc.update(forbiddenRec, forbiddenReq, userID)
	if forbiddenRec.Code != http.StatusForbidden {
		t.Fatalf("managed field update = %d, want 403", forbiddenRec.Code)
	}

	// Verify locale form safe redirect fallback
	for _, ret := range []string{"//evil.example", "/\\evil.example", "https://evil.example"} {
		formReq := httptest.NewRequest(http.MethodPost, "/user/settings/locale", strings.NewReader("locale=en&return="+ret))
		formReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		formRec := httptest.NewRecorder()
		svc.updateLocaleForm(formRec, formReq, userID)
		if formRec.Code != http.StatusSeeOther || formRec.Header().Get("Location") != "/user/settings" {
			t.Fatalf("unsafe return %q -> code=%d loc=%q", ret, formRec.Code, formRec.Header().Get("Location"))
		}
	}

	// Verify spelling learn/unlearn + oversized word rejection
	learnReq := httptest.NewRequest(http.MethodPost, "/spelling/learn", strings.NewReader(`{"word":"Syntrofic"}`))
	learnRec := httptest.NewRecorder()
	svc.learn(learnRec, learnReq, userID)
	if learnRec.Code != http.StatusNoContent {
		t.Fatalf("learn word = %d %s", learnRec.Code, learnRec.Body.String())
	}

	hugeWordReq := httptest.NewRequest(http.MethodPost, "/spelling/learn", strings.NewReader(`{"word":"`+strings.Repeat("a", 300)+`"}`))
	hugeWordRec := httptest.NewRecorder()
	svc.learn(hugeWordRec, hugeWordReq, userID)
	if hugeWordRec.Code != http.StatusBadRequest {
		t.Fatalf("oversized word = %d, want 400", hugeWordRec.Code)
	}

	// Verify HTTP/2 / chunked empty-body POST /tutorial/{key}/postpone (ContentLength = -1)
	key := TutorialKeys()[0]
	postponeReq := httptest.NewRequest(http.MethodPost, "/tutorial/"+key+"/postpone", strings.NewReader(""))
	postponeReq.ContentLength = -1
	postponeReq.SetPathValue("tutorialKey", key)
	postponeRec := httptest.NewRecorder()
	svc.updateTutorial(false)(postponeRec, postponeReq, userID)
	if postponeRec.Code != http.StatusNoContent {
		t.Fatalf("chunked empty-body tutorial postpone = %d %s, want 204", postponeRec.Code, postponeRec.Body.String())
	}

	state, err := svc.Load(ctx, userID)
	if err != nil {
		t.Fatal(err)
	}
	if state.Locale != "en" || len(state.LearnedWords) != 1 || state.LearnedWords[0] != "Syntrofic" || len(state.InactiveTutorials) != 1 {
		t.Fatalf("unexpected loaded preferences state: %+v", state)
	}

	unlearnReq := httptest.NewRequest(http.MethodPost, "/spelling/unlearn", strings.NewReader(`{"word":"Syntrofic"}`))
	unlearnRec := httptest.NewRecorder()
	svc.unlearn(unlearnRec, unlearnReq, userID)
	if unlearnRec.Code != http.StatusNoContent {
		t.Fatalf("unlearn word = %d", unlearnRec.Code)
	}

	infoRec := httptest.NewRecorder()
	svc.personalInfo(infoRec, httptest.NewRequest(http.MethodGet, "/user/personal_info", nil), userID)
	if infoRec.Code != http.StatusOK || infoRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("personalInfo = %d headers=%v", infoRec.Code, infoRec.Header())
	}
	_ = auth.User{}
}
