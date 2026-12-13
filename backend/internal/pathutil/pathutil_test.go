package pathutil

import (
	"strings"
	"testing"
)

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
