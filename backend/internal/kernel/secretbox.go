package kernel

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
)

const SecretBoxKeySize = 32

var ErrInvalidSecretKey = errors.New("encryption key must be 32 bytes")

// SecretBox provides authenticated AES-256-GCM symmetric encryption
// using the standard 12-byte random-nonce layout [nonce || ciphertext || tag].
type SecretBox struct {
	aead cipher.AEAD
}

// NewSecretBoxFromBytes constructs a SecretBox from a raw 32-byte AES-256 key.
func NewSecretBoxFromBytes(key []byte) (*SecretBox, error) {
	if len(key) != SecretBoxKeySize {
		return nil, ErrInvalidSecretKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &SecretBox{aead: aead}, nil
}

// NewSecretBoxFromBase64 constructs a SecretBox from an unpadded base64url-encoded 32-byte key.
func NewSecretBoxFromBase64(encoded string) (*SecretBox, error) {
	key, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(key) != SecretBoxKeySize {
		return nil, ErrInvalidSecretKey
	}
	return NewSecretBoxFromBytes(key)
}

// Seal encrypts and authenticates plaintext with optional associated data aad.
func (b *SecretBox) Seal(plaintext, aad []byte) []byte {
	if b == nil || b.aead == nil {
		panic("kernel: Seal called on uninitialized SecretBox")
	}
	return b.aead.Seal(nil, nil, plaintext, aad)
}

// Open decrypts and authenticates ciphertext using associated data aad.
func (b *SecretBox) Open(ciphertext, aad []byte) ([]byte, error) {
	if b == nil || b.aead == nil {
		return nil, ErrInvalidSecretKey
	}
	return b.aead.Open(nil, nil, ciphertext, aad)
}
