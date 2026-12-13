// Package objectid validates and generates 24-character lowercase hexadecimal identifiers.
package objectid

import (
	"crypto/rand"
	"encoding/hex"
)

// Valid reports whether s is a 24-character lowercase hexadecimal identifier.
func Valid(s string) bool {
	if len(s) != 24 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// New generates a random 24-character lowercase hexadecimal identifier.
func New() string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
