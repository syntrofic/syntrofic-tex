package dropboxsync

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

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
		{"size limit stops retrying", errLimit, false, true, false},
		{"unlinked is terminal", errUnlinked, false, false, false},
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
