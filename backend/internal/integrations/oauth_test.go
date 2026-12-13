package integrations

import (
	"crypto/rand"
	"net/http"
	"testing"
	"time"

	"github.com/syntrofic/syntrofic-tex/backend/internal/kernel"
)

func TestNoRedirectClientAndSealJSON(t *testing.T) {
	c := NoRedirectClient(&http.Client{}, 15*time.Second)
	if c.Timeout != 15*time.Second {
		t.Fatalf("expected default timeout 15s, got %v", c.Timeout)
	}
	if err := c.CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
		t.Fatalf("expected ErrUseLastResponse, got %v", err)
	}

	n, err := Nonce(32)
	if err != nil || len(n) != 43 {
		t.Fatalf("unexpected nonce %q err=%v", n, err)
	}
	if got := SHA256Bytes("abc"); len(got) != 32 {
		t.Fatalf("expected 32-byte digest, got %d", len(got))
	}

	key := make([]byte, 32)
	_, _ = rand.Read(key)
	box, err := kernel.NewSecretBoxFromBytes(key)
	if err != nil {
		t.Fatal(err)
	}
	type payload struct {
		Token string `json:"token"`
	}
	sealed, err := SealJSON(box, "aad:1", payload{Token: "secret"})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := OpenJSON[payload](box, "aad:1", sealed)
	if err != nil || opened.Token != "secret" {
		t.Fatalf("unexpected OpenJSON result: %+v err=%v", opened, err)
	}
	if _, err := OpenJSON[payload](box, "aad:2", sealed); err == nil {
		t.Fatal("expected AAD mismatch error")
	}
}
