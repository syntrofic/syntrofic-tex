package buildinfo

import "testing"

func TestDefaultRevision(t *testing.T) {
	if Revision == "" {
		t.Fatal("buildinfo.Revision must not be empty")
	}
}
