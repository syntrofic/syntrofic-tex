package secretbox

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"testing"
)

func TestRoundTripAndWireCompatibility(t *testing.T) {
	var key [KeySize]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	encoded := base64.RawURLEncoding.EncodeToString(key[:])
	box, err := NewFromBase64(encoded)
	if err != nil {
		t.Fatal(err)
	}

	plaintext := []byte("oauth-secret-payload")
	aad := []byte("provider\x00user")
	sealed := box.Seal(plaintext, aad)
	opened, err := box.Open(sealed, aad)
	if err != nil || !bytes.Equal(opened, plaintext) {
		t.Fatalf("Open failed: %v %q", err, opened)
	}
	if _, err := box.Open(sealed, []byte("wrong-aad")); err == nil {
		t.Fatal("expected AAD mismatch to fail")
	}
	tampered := append([]byte(nil), sealed...)
	tampered[len(tampered)-1] ^= 0xff
	if _, err := box.Open(tampered, aad); err == nil {
		t.Fatal("expected tampered ciphertext to fail")
	}

	// Verify byte-format compatibility with explicit 12-byte prepended nonce (e.g. remotesync).
	block, err := aes.NewCipher(key[:])
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	nonce := make([]byte, gcm.NonceSize())
	_, _ = rand.Read(nonce)
	legacy := gcm.Seal(nonce, nonce, plaintext, aad)
	got, err := box.Open(legacy, aad)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("legacy GCM compatibility failed: %v %q", err, got)
	}

	if _, err := NewFromBytes([]byte("short")); err == nil {
		t.Fatal("expected short key to fail")
	}
	if _, err := NewFromBase64("not-valid-base64!!!"); err == nil {
		t.Fatal("expected invalid base64 key to fail")
	}
	if _, err := NewFromBase64(base64.URLEncoding.EncodeToString(key[:])); err == nil {
		t.Fatal("expected padded base64url key to fail")
	}
	var nilBox *Box
	if _, err := nilBox.Open(sealed, aad); err != ErrInvalidKey {
		t.Fatalf("nil Box.Open = %v, want ErrInvalidKey", err)
	}
	var zeroBox Box
	if _, err := zeroBox.Open(sealed, aad); err != ErrInvalidKey {
		t.Fatalf("zero Box.Open = %v, want ErrInvalidKey", err)
	}
}
