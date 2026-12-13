package dropboxsync

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/gitbridge"
	"github.com/syntrofic/syntrofic-tex/backend/internal/projects"
)

func TestClassifySyncError(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		err                       error
		retry, permanent, revoked bool
	}{
		{"nil", nil, false, false, false},
		{"conflict stops retrying", errFilesConflict, false, true, false},
		{"invalid path stops retrying", projects.ErrInvalid, false, true, false},
		{"project entry limit stops retrying", projects.ErrLimit, false, true, false},
		{"upload too large stops retrying", projects.ErrUploadTooLarge, false, true, false},
		{"gitbridge invalid stops retrying", gitbridge.ErrInvalid, false, true, false},
		{"size limit stops retrying", errLimit, false, true, false},
		{"unlinked is terminal", errUnlinked, false, false, false},
		{"feature forbidden is terminal", projects.ErrForbidden, false, false, false},
		{"gitbridge concurrent conflict retries transiently", gitbridge.ErrConflict, true, false, false},
		{"revoked sentinel", errAuthRevoked, false, false, true},
		{"401 remote error", &remoteError{status: http.StatusUnauthorized}, false, false, true},
		{"invalid_grant 400", &remoteError{status: http.StatusBadRequest, tag: "invalid_grant"}, false, false, true},
		{"invalid_access_token", &remoteError{status: http.StatusUnauthorized, tag: "invalid_access_token/..."}, false, false, true},
		{"transient remote error retries", errRemote, true, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			retry, permanent, revoked := classifySyncError(tc.err)
			if retry != tc.retry || permanent != tc.permanent || revoked != tc.revoked {
				t.Fatalf("got (%v,%v,%v), want (%v,%v,%v)", retry, permanent, revoked, tc.retry, tc.permanent, tc.revoked)
			}
		})
	}
}

func TestProviderRefreshDetectsRevokedGrant(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"refresh token revoked"}`))
	}))
	t.Cleanup(server.Close)

	p := newProvider(server.Client(), "k", "s", "https://tex.example/user/dropbox/oauth/callback")
	p.api = server.URL
	_, err := p.refresh(t.Context(), "revoked-refresh-token")
	if !errors.Is(err, errAuthRevoked) {
		t.Fatalf("got %v, want errAuthRevoked", err)
	}
}

func TestVerifyWebhookValidatesPrintableASCIIChallenge(t *testing.T) {
	for _, bad := range []string{"", "line1\r\nline2", "bad\x00nul", strings.Repeat("a", 4097)} {
		req := httptest.NewRequest(http.MethodGet, "/dropbox/webhook", nil)
		q := req.URL.Query()
		q.Set("challenge", bad)
		req.URL.RawQuery = q.Encode()
		rec := httptest.NewRecorder()
		verifyWebhook(rec, req)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("challenge %q returned %d, want 400", bad, rec.Code)
		}
	}
	req := httptest.NewRequest(http.MethodGet, "/dropbox/webhook?challenge=Abc-123_xyz", nil)
	rec := httptest.NewRecorder()
	verifyWebhook(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "Abc-123_xyz" {
		t.Fatalf("valid challenge returned (%d, %q)", rec.Code, rec.Body.String())
	}
}
