package projectmcp

import (
	"bytes"
	"encoding/base64"
	"strings"
	"testing"
	"time"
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
