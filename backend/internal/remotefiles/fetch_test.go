package remotefiles

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"testing"
)

func TestRejectsNonPublicAddresses(t *testing.T) {
	for _, address := range []string{
		"127.0.0.1", "10.0.0.5", "169.254.1.1", "100.64.0.1", "198.18.1.1", "192.0.2.1",
		"::1", "::ffff:192.168.0.1", "fd00::1", "64:ff9b::a00:1", "2001:db8::1",
	} {
		if publicAddress(netip.MustParseAddr(address)) {
			t.Fatalf("accepted nonpublic address %s", address)
		}
	}
	for _, address := range []string{"1.1.1.1", "2606:4700:4700::1111"} {
		if !publicAddress(netip.MustParseAddr(address)) {
			t.Fatalf("rejected public address %s", address)
		}
	}
	for _, target := range []string{
		"http://localhost:8080/source", "http://127.0.0.1/source", "http://[::1]/source",
		"file:///tmp/source", "http://user@public.example/source", "http://a.local/source",
	} {
		if _, err := Fetch(t.Context(), target, 5); !errors.Is(err, ErrAddress) {
			t.Fatalf("Fetch(%s) returned %v", target, err)
		}
	}
	if _, err := dialPublic(t.Context(), "tcp", "localhost:8080"); !errors.Is(err, ErrAddress) {
		t.Fatalf("dial tried a hostname resolving to a local address: %v", err)
	}
}

func TestAllowlistedHostAnd2xxResponse(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)

	if _, err := Fetch(t.Context(), srv.URL, 1024); !errors.Is(err, ErrAddress) {
		t.Fatalf("expected non-allowlisted loopback fetch to fail with ErrAddress, got %v", err)
	}

	t.Setenv("SYNTROFIC_TEX_LINKED_URL_ALLOWED_HOSTS", "127.0.0.1")
	got, err := Fetch(t.Context(), srv.URL, 1024)
	if err != nil || string(got) != "ok" {
		t.Fatalf("allowlisted 201 fetch failed: got=%q err=%v", got, err)
	}
}

func TestValidPublicTargetAndFetchLimitsAndRedirects(t *testing.T) {
	for _, bad := range []string{
		"http://postgres:5432/",
		"http://casdoor:8000/",
		"http://127.1/",
		"http://0177.0.0.1/",
		"http://2130706433/",
		"http://0x7f.0x0.0x0.0x1/",
		"http://100.100.100.200/latest/meta-data/",
		"http://169.254.169.254/latest/meta-data/",
		"http://a.local/file",
		"http://a.localhost/file",
		"ftp://example.com/file",
	} {
		if ValidPublicTarget(bad) {
			t.Fatalf("ValidPublicTarget(%q) = true, want false", bad)
		}
	}
	if !ValidPublicTarget("https://arxiv.org/pdf/2401.00001.pdf") {
		t.Fatal("ValidPublicTarget rejected valid public URL")
	}

	// ValidPublicTarget must ignore SYNTROFIC_TEX_LINKED_URL_ALLOWED_HOSTS.
	t.Setenv("SYNTROFIC_TEX_LINKED_URL_ALLOWED_HOSTS", "127.0.0.1")
	if ValidPublicTarget("http://127.0.0.1:8080/file") {
		t.Fatal("ValidPublicTarget consulted local host allowlist")
	}

	// Verify body size limit (exact limit succeeds, limit+1 returns ErrTooLarge).
	payloadSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect-internal" {
			http.Redirect(w, r, "http://169.254.169.254/latest/meta-data/", http.StatusFound)
			return
		}
		w.Header().Set("Transfer-Encoding", "chunked")
		_, _ = w.Write([]byte("12345"))
	}))
	t.Cleanup(payloadSrv.Close)

	if data, err := Fetch(t.Context(), payloadSrv.URL, 5); err != nil || string(data) != "12345" {
		t.Fatalf("exact maxBytes Fetch = (%q, %v)", data, err)
	}
	if _, err := Fetch(t.Context(), payloadSrv.URL, 4); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("oversized chunked Fetch = %v, want ErrTooLarge", err)
	}
	if _, err := Fetch(t.Context(), payloadSrv.URL+"/redirect-internal", 100); !errors.Is(err, ErrAddress) {
		t.Fatalf("redirect to link-local metadata = %v, want ErrAddress", err)
	}

	// Ambient HTTP_PROXY must not bypass SSRF rejection when host is not allowlisted.
	proxyCalled := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxyCalled = true
		_, _ = w.Write([]byte("proxied"))
	}))
	t.Cleanup(proxySrv.Close)
	t.Setenv("SYNTROFIC_TEX_LINKED_URL_ALLOWED_HOSTS", "")
	t.Setenv("HTTP_PROXY", proxySrv.URL)
	if _, err := Fetch(t.Context(), "http://127.0.0.1:9/secret", 100); !errors.Is(err, ErrAddress) || proxyCalled {
		t.Fatalf("HTTP_PROXY bypassed SSRF guard: err=%v proxyCalled=%v", err, proxyCalled)
	}
}
