package projectmcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestCompileDownloadTokenScopeAndLifetime(t *testing.T) {
	keyBytes := bytes.Repeat([]byte{1}, 32)
	key, err := ParseDownloadKey(base64.RawURLEncoding.EncodeToString(keyBytes))
	if err != nil || !bytes.Equal(key, keyBytes) {
		t.Fatal("valid signing key refused")
	}
	if _, err := ParseDownloadKey("short"); err == nil {
		t.Fatal("accepted an invalid signing key")
	}
	now := time.Unix(1800000000, 0)
	const project = "0123456789abcdef01234567"
	payload := downloadClaims{ProjectID: project, UserID: strings.Repeat("a", 24), BuildID: strings.Repeat("b", 24), File: "output.pdf"}
	token, err := signCompileDownload(key, &payload, now)
	if err != nil {
		t.Fatal(err)
	}
	claims, ok := compileDownloadClaims(key, token, project, now.Add(downloadLinkTTL-time.Second))
	if !ok || claims.BuildID != payload.BuildID || claims.UserID != payload.UserID || claims.File != "output.pdf" {
		t.Fatal("signed claims were not available before the deadline")
	}
	header, signature, _ := strings.Cut(token, ".")
	for _, candidate := range []struct {
		key     []byte
		token   string
		project string
		time    time.Time
	}{
		{nil, token, project, now},
		{bytes.Repeat([]byte{2}, 32), token, project, now},
		{key, header + ".A" + signature[1:], project, now},
		{key, token, strings.Repeat("c", 24), now},
		{key, token, project, now.Add(downloadLinkTTL)},
	} {
		if _, ok := compileDownloadClaims(candidate.key, candidate.token, candidate.project, candidate.time); ok {
			t.Fatal("accepted a disabled, tampered, cross-project or expired link")
		}
	}
}

func TestMaintenanceBlocksMCPAndDownload(t *testing.T) {
	service := New(nil, nil, Config{
		EditorOpen: func(context.Context) (bool, error) { return false, nil },
	})
	mux := http.NewServeMux()
	service.Register(mux)

	mcpRes := httptest.NewRecorder()
	mux.ServeHTTP(mcpRes, httptest.NewRequest(http.MethodPost, "/project/0123456789abcdef01234567/mcp", strings.NewReader("{}")))
	if mcpRes.Code != http.StatusServiceUnavailable || !strings.Contains(mcpRes.Body.String(), "maintenance") {
		t.Fatalf("MCP during maintenance: code=%d body=%s", mcpRes.Code, mcpRes.Body.String())
	}

	dlRes := httptest.NewRecorder()
	mux.ServeHTTP(dlRes, httptest.NewRequest(http.MethodGet, "/project/0123456789abcdef01234567/mcp/download/tok", nil))
	if dlRes.Code != http.StatusServiceUnavailable {
		t.Fatalf("MCP download during maintenance: code=%d", dlRes.Code)
	}

	if points, secs := toolLimit("download_output_file"); points != 1000 || secs != 3600 {
		t.Fatalf("unexpected download_output_file limit: %d/%ds", points, secs)
	}
}

func TestUpdateProjectSettingsChecksRoleAndSpellCheck(t *testing.T) {
	s := &Service{}
	if _, err := s.updateProjectSettings(t.Context(), actor{Role: "readOnly"}, settingsInput{}); !errors.Is(err, projects.ErrForbidden) {
		t.Fatalf("readOnly empty update_settings got %v, want ErrForbidden", err)
	}
	if _, err := s.updateProjectSettings(t.Context(), actor{Role: "review"}, settingsInput{}); !errors.Is(err, projects.ErrForbidden) {
		t.Fatalf("review empty update_settings got %v, want ErrForbidden", err)
	}
	bad := "not-a-locale!"
	if _, err := s.updateProjectSettings(t.Context(), actor{Role: "owner"}, settingsInput{SpellCheckLanguage: &bad}); !errors.Is(err, projects.ErrInvalid) {
		t.Fatalf("invalid spellCheckLanguage got %v, want ErrInvalid", err)
	}
	if _, err := s.updateProjectSettings(t.Context(), actor{Role: "owner"}, settingsInput{}); err != nil {
		t.Fatalf("owner empty update_settings got %v", err)
	}
}
