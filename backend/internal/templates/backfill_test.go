package templates

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"slices"
	"testing"
)

func TestExtractSnapshotImageIDs(t *testing.T) {
	const (
		imgA = "12345678-1234-4abc-8abc-123456789abc"
		imgB = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	)
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	err := json.NewEncoder(gz).Encode(map[string]any{
		"Files": []map[string]any{
			{"Path": "main.tex", "Kind": "doc"},
			{"Path": "fig1.png", "Kind": "file", "image": map[string]any{"object_id": imgA}},
			{"Path": "fig1-copy.png", "Kind": "file", "image": map[string]any{"object_id": imgA}},
			{"Path": "builtin.png", "Kind": "file", "image": map[string]any{"builtin": "sample.png"}},
			{"Path": "bad.png", "Kind": "file", "image": map[string]any{"object_id": "not-a-uuid"}},
			{"Path": "fig2.jpg", "Kind": "file", "image": map[string]any{"object_id": imgB}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := extractSnapshotImageIDs(buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	want := []string{imgA, imgB}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}
