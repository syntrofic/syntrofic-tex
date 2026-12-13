// Package secretbox provides authenticated AES-256-GCM symmetric encryption
// using the standard 12-byte random-nonce layout [nonce || ciphertext || tag].
package secretbox

import (
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"errors"
)

const KeySize = 32

var ErrInvalidKey = errors.New("encryption key must be 32 bytes")

type Box struct {
	aead cipher.AEAD
}

// NewFromBytes constructs a Box from a raw 32-byte AES-256 key.
func NewFromBytes(key []byte) (*Box, error) {
	if len(key) != KeySize {
		return nil, ErrInvalidKey
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		return nil, err
	}
	return &Box{aead: aead}, nil
}

// NewFromBase64 constructs a Box from an unpadded base64url-encoded 32-byte key.
func NewFromBase64(encoded string) (*Box, error) {
	key, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil || len(key) != KeySize {
		return nil, ErrInvalidKey
	}
	return NewFromBytes(key)
}

// Seal encrypts and authenticates plaintext with optional associated data aad.
func (b *Box) Seal(plaintext, aad []byte) []byte {
	if b == nil || b.aead == nil {
		panic("secretbox: Seal called on uninitialized Box")
	}
	return b.aead.Seal(nil, nil, plaintext, aad)
}

// Open decrypts and authenticates ciphertext using associated data aad.
func (b *Box) Open(ciphertext, aad []byte) ([]byte, error) {
	if b == nil || b.aead == nil {
		return nil, ErrInvalidKey
	}
	return b.aead.Open(nil, nil, ciphertext, aad)
}
