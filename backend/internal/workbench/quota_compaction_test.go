package workbench

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/auth"
	"github.com/syntrofic/syntrofic-tex/backend/internal/postgres"
)

func TestChatCompactsBeforeCondensingAndEnforcesMultiStepAndFallbackQuota(t *testing.T) {
	dsn := os.Getenv("SYNTROFIC_TEX_WORKBENCH_TEST_DATABASE_URL")
	if dsn == "" {
		dsn = os.Getenv("SYNTROFIC_TEX_TEST_DATABASE_URL")
	}
	if dsn == "" {
		t.Skip("set SYNTROFIC_TEX_TEST_DATABASE_URL for workbench PostgreSQL quota test")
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

	var idBytes [12]byte
	_, _ = rand.Read(idBytes[:])
	userID := hex.EncodeToString(idBytes[:])
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.users (id, issuer, subject, email, first_name)
		VALUES ($1, 'workbench-test', $1, $1 || '@example.test', 'WB')`, userID); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = db.Exec(`DELETE FROM syntrofic_tex.users WHERE id=$1`, userID)
	}()

	var tokenBytes [32]byte
	_, _ = rand.Read(tokenBytes[:])
	sessionToken := base64.RawURLEncoding.EncodeToString(tokenBytes[:])
	sessionHash := sha256.Sum256([]byte(sessionToken))
	if _, err := db.ExecContext(ctx, `
		INSERT INTO syntrofic_tex.sessions (token_hash, user_id, expires_at)
		VALUES ($1, $2, CURRENT_TIMESTAMP + interval '1 hour')`, sessionHash[:], userID); err != nil {
		t.Fatal(err)
	}

	oidc := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		origin := "http://" + r.Host
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"issuer": origin, "authorization_endpoint": origin + "/auth",
			"token_endpoint": origin + "/token", "jwks_uri": origin + "/jwks",
		})
	}))
	defer oidc.Close()
	identity, err := auth.New(ctx, db, auth.Config{
		Issuer: oidc.URL, ClientID: "wb", ClientSecret: "wb", RedirectURL: "http://127.0.0.1:8080/auth/callback",
	})
	if err != nil {
		t.Fatal(err)
	}

	var sawRawToolFinding atomic.Bool
	var stepCalls atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/chat/completions":
			body := fixtureRequest(t, w, r, r.URL.Path)
			if body == "" {
				return
			}
			if strings.Contains(body, "Summarize the earlier part") {
				if strings.Contains(body, "UNIQUE_RAW_TOOL_FINDING") {
					sawRawToolFinding.Store(true)
				}
				// Deliberately omit usage chunk to verify fallback token accounting!
				fixtureSSE(w, `{"choices":[{"index":0,"delta":{"content":"Summary preserved."},"finish_reason":"stop"}]}`, "[DONE]")
				return
			}
			n := stepCalls.Add(1)
			if n == 1 {
				// Step 1 calls server tool web_search and consumes 40 tokens, exhausting the 50-token quota.
				fixtureSSE(w,
					`{"choices":[{"index":0,"delta":{"tool_calls":[{"index":0,"id":"call_s1","function":{"name":"web_search","arguments":"{\"query\":\"latex\"}"}}]},"finish_reason":"tool_calls"}]}`,
					`{"choices":[],"usage":{"total_tokens":60}}`, "[DONE]")
				return
			}
			fixtureSSE(w, `{"choices":[{"index":0,"delta":{"content":"Should not run step 2 after quota exhaustion"},"finish_reason":"stop"}]}`, "[DONE]")
		case "/search":
			_, _ = fmt.Fprint(w, `{"results":[{"title":"Latex","url":"https://example.org/latex","content":"ok"}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()

	svc, err := New(db, Config{
		Enabled:      true,
		BaseURL:      provider.URL + "/v1",
		APIKey:       "fixture-key",
		Model:        "fixture",
		APIMode:      "chat",
		TokenQuota:   500000,
		WebSearchKey: "search-key",
		WebSearchURL: provider.URL + "/search",
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	svc.Register(mux)
	handler := identity.Middleware(mux)

	// 1. Verify chatHTTP runs compactHistory BEFORE condenseOutputs wipes earlier tool outputs,
	// and charges fallback tokens even when the provider omits usage chunks.
	hugeToolOutput, _ := json.Marshal("UNIQUE_RAW_TOOL_FINDING " + strings.Repeat("字", 105000))
	compactionPayload, err := json.Marshal(chatRequest{
		Messages: []uiMessage{
			{ID: "u1", Role: "user", Parts: []uiPart{{Type: "text", Text: "Read main.tex"}}},
			{ID: "a1", Role: "assistant", Parts: []uiPart{{
				Type: "tool-get_file", State: "output-available", ToolCallID: "call_old",
				Input: json.RawMessage(`{"path":"main.tex"}`), Output: hugeToolOutput,
			}}},
			{ID: "u2", Role: "user", Parts: []uiPart{{Type: "text", Text: "Now explain"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	req1 := httptest.NewRequest(http.MethodPost, "/workbench/chat", strings.NewReader(string(compactionPayload)))
	req1.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: sessionToken})
	res1 := httptest.NewRecorder()
	handler.ServeHTTP(res1, req1)
	if res1.Code != http.StatusOK || !sawRawToolFinding.Load() || !strings.Contains(res1.Body.String(), `"type":"data-compaction"`) {
		t.Fatalf("compaction did not see raw tool output before condenseOutputs: code=%d saw=%v body=%s",
			res1.Code, sawRawToolFinding.Load(), res1.Body.String())
	}
	rem, _, limited, err := svc.Remaining(ctx, userID)
	if err != nil || !limited || rem >= 500000 {
		t.Fatalf("fallback token accounting did not charge omitted-usage turns: rem=%d limited=%v err=%v", rem, limited, err)
	}

	// 2. Lower quota to remaining+10 so step 1 (60 tokens) exhausts quota and step 2 is blocked mid-loop!
	used := 500000 - rem
	svc.config.TokenQuota = used + 10
	stepCalls.Store(0)
	multiStepPayload := `{"enabledTools":["web_search"],"messages":[{"id":"u3","role":"user","parts":[{"type":"text","text":"Search twice"}]}]}`
	req2 := httptest.NewRequest(http.MethodPost, "/workbench/chat", strings.NewReader(multiStepPayload))
	req2.AddCookie(&http.Cookie{Name: "syntrofic_tex_session", Value: sessionToken})
	res2 := httptest.NewRecorder()
	handler.ServeHTTP(res2, req2)
	if stepCalls.Load() != 1 || !strings.Contains(res2.Body.String(), "ai_token_quota_exceeded") {
		t.Fatalf("expected multi-step server tool loop to stop after quota exhaustion (calls=%d): %s",
			stepCalls.Load(), res2.Body.String())
	}
}
