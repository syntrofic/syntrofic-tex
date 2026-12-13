package projectmcp

import (
	"crypto/tls"
	"net/http/httptest"
	"testing"
)

func TestRequestOriginSanitizesHostAndHonorsTrustedProxy(t *testing.T) {
	t.Setenv("SYNTROFIC_TEX_TRUST_PROXY", "")

	req := httptest.NewRequest("POST", "http://tex.example.org:8443/project/p1/mcp", nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	if got := requestOrigin(req); got != "http://tex.example.org:8443" {
		t.Fatalf("untrusted proxy origin = %q", got)
	}

	t.Setenv("SYNTROFIC_TEX_TRUST_PROXY", "true")
	if got := requestOrigin(req); got != "https://tex.example.org:8443" {
		t.Fatalf("trusted proxy origin = %q", got)
	}

	tlsReq := httptest.NewRequest("POST", "http://tex.example.org/project/p1/mcp", nil)
	tlsReq.TLS = &tls.ConnectionState{}
	if got := requestOrigin(tlsReq); got != "https://tex.example.org" {
		t.Fatalf("tls origin = %q", got)
	}

	for _, badHost := range []string{
		"",
		"evil.example/../../steal",
		"user@evil.example",
		"evil.example?foo=1",
		"evil.example#frag",
		"evil.example\r\nX-Injected: 1",
		"evil example.org",
	} {
		bad := httptest.NewRequest("POST", "http://localhost/project/p1/mcp", nil)
		bad.Host = badHost
		if got := requestOrigin(bad); got != "http://localhost" {
			t.Fatalf("badHost %q produced %q, want http://localhost", badHost, got)
		}
	}
}
