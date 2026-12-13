package accountfeatures

import "testing"

func TestOverridesCount(t *testing.T) {
	if (Overrides{}).Count() != 0 {
		t.Fatal("empty overrides must have count 0")
	}
	n := 3
	b := false
	o := Overrides{
		CompileTimeout: &n,
		Collaborators:  &n,
		Versioning:     &b,
		TrackChanges:   &b,
		SymbolPalette:  &b,
		GitBridge:      &b,
		Dropbox:        &b,
		GitHub:         &b,
		GitLab:         &b,
		Gitea:          &b,
		Zotero:         &b,
		Mendeley:       &b,
	}
	if got := o.Count(); got != 12 {
		t.Fatalf("Count() = %d, want 12", got)
	}
}
