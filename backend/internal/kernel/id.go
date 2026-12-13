// Package kernel holds zero-dependency foundational identifiers, path validators,
// authenticated encryption boxes, and in-process event bus contracts.
package kernel

import (
	"crypto/rand"
	"encoding/hex"
)

// ValidObjectID reports whether s is a 24-character lowercase hexadecimal identifier.
func ValidObjectID(s string) bool {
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

// NewObjectID generates a random 24-character lowercase hexadecimal identifier.
func NewObjectID() string {
	var raw [12]byte
	_, _ = rand.Read(raw[:])
	return hex.EncodeToString(raw[:])
}
