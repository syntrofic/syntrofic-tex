// Package pathutil centralizes canonical project entry name and relative path validation.
package pathutil

import (
	"path"
	"strings"
	"unicode"
	"unicode/utf8"
)

// UTF16Len returns the number of UTF-16 code units in s.
func UTF16Len(s string) int {
	n := 0
	for _, r := range s {
		if r > 0xffff {
			n += 2
		} else {
			n++
		}
	}
	return n
}

// ValidSegment reports whether name is a single normalized, non-control path component.
func ValidSegment(name string) bool {
	return name != "" && name != "." && name != ".." && len(name) <= 255 &&
		utf8.ValidString(name) && !strings.ContainsAny(name, "/\\") &&
		strings.IndexFunc(name, unicode.IsControl) < 0
}

// ValidEntryName validates a user-visible folder, document, or file name inside a project tree.
func ValidEntryName(name string) bool {
	return ValidSegment(name) && strings.TrimSpace(name) != "" && UTF16Len(name) < 150
}

// ValidRelativePath validates a normalized relative POSIX path without traversal,
// leading slashes, empty segments, backslashes, or control characters.
func ValidRelativePath(value string) bool {
	if value == "" || len(value) > 4096 || !utf8.ValidString(value) ||
		strings.HasPrefix(value, "/") || strings.ContainsAny(value, "\\") ||
		path.Clean(value) != value || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return false
	}
	for _, part := range strings.Split(value, "/") {
		if !ValidSegment(part) {
			return false
		}
	}
	return true
}
