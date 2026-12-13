package kernel

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
)

func TestValidAndNewObjectID(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 64; i++ {
		id := NewObjectID()
		if !ValidObjectID(id) {
			t.Fatalf("generated ID %q is not valid", id)
		}
		if seen[id] {
			t.Fatalf("duplicate generated ID %q", id)
		}
		seen[id] = true
	}
	for _, valid := range []string{
		"0123456789abcdef01234567",
		"000000000000000000000000",
		"ffffffffffffffffffffffff",
	} {
		if !ValidObjectID(valid) {
			t.Fatalf("expected ValidObjectID(%q) == true", valid)
		}
	}
	for _, invalid := range []string{
		"",
		"0123456789abcdef0123456",
		"0123456789abcdef012345678",
		"0123456789ABCDEF01234567",
		"0123456789abcdef0123456g",
		" 123456789abcdef01234567",
	} {
		if ValidObjectID(invalid) {
			t.Fatalf("expected ValidObjectID(%q) == false", invalid)
		}
	}
}

func TestValidEntryName(t *testing.T) {
	valid := []string{"main.tex", "章节.tex", "a b.pdf", strings.Repeat("x", 149)}
	for _, name := range valid {
		if !ValidEntryName(name) {
			t.Errorf("ValidEntryName(%q) = false, want true", name)
		}
	}
	invalid := []string{"", "   ", ".", "..", "a/b", `a\b`, "a\nb", "a\x00b", strings.Repeat("x", 150), strings.Repeat("😀", 80)}
	for _, name := range invalid {
		if ValidEntryName(name) {
			t.Errorf("ValidEntryName(%q) = true, want false", name)
		}
	}
}

func TestValidRelativePath(t *testing.T) {
	valid := []string{"main.tex", "sections/intro.tex", "a/b/c.png", "output.synctex.gz"}
	for _, p := range valid {
		if !ValidRelativePath(p) {
			t.Errorf("ValidRelativePath(%q) = false, want true", p)
		}
	}
	invalid := []string{
		"", ".", "..", "/main.tex", "../main.tex", "a/../main.tex", "a//b.tex",
		"a/./b.tex", `a\b.tex`, "a/\x00b.tex", "a/\nb.tex",
		strings.Repeat("x", 256) + ".tex", strings.Repeat("a/", 2050) + "b.tex",
	}
	for _, p := range invalid {
		if ValidRelativePath(p) {
			t.Errorf("ValidRelativePath(%q) = true, want false", p)
		}
	}
}

func TestSecretBoxRoundTripAndWireCompatibility(t *testing.T) {
	var key [SecretBoxKeySize]byte
	for i := range key {
		key[i] = byte(i + 1)
	}
	encoded := base64.RawURLEncoding.EncodeToString(key[:])
	box, err := NewSecretBoxFromBase64(encoded)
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

	if _, err := NewSecretBoxFromBytes([]byte("short")); err == nil {
		t.Fatal("expected short key to fail")
	}
	if _, err := NewSecretBoxFromBase64("not-valid-base64!!!"); err == nil {
		t.Fatal("expected invalid base64 key to fail")
	}
	if _, err := NewSecretBoxFromBase64(base64.URLEncoding.EncodeToString(key[:])); err == nil {
		t.Fatal("expected padded base64url key to fail")
	}
	var nilBox *SecretBox
	if _, err := nilBox.Open(sealed, aad); err != ErrInvalidSecretKey {
		t.Fatalf("nil SecretBox.Open = %v, want ErrInvalidSecretKey", err)
	}
	var zeroBox SecretBox
	if _, err := zeroBox.Open(sealed, aad); err != ErrInvalidSecretKey {
		t.Fatalf("zero SecretBox.Open = %v, want ErrInvalidSecretKey", err)
	}
}
