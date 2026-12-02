package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io"
	"strings"
	"testing"
)

func TestCompileArtifactValidation(t *testing.T) {
	var body bytes.Buffer
	syncWriter := gzip.NewWriter(&body)
	if _, err := syncWriter.Write([]byte("SyncTeX Version:1\nInput:1:paper.tex\n")); err != nil {
		t.Fatal(err)
	}
	if err := syncWriter.Close(); err != nil {
		t.Fatal(err)
	}

	artifacts := map[string][]byte{
		"paper.pdf":        []byte("%PDF-1.5"),
		"paper.log":        []byte("FandolSong-Regular"),
		"paper.bbl":        []byte(`\bibitem{lamport}`),
		"paper.synctex.gz": body.Bytes(),
		"synctex-view.txt": []byte("Page:1\n"),
		"synctex-edit.txt": []byte("Input:paper.tex\nLine:9\n"),
	}
	bundle := packArtifacts(t, artifacts)
	files, err := readArtifacts(bundle)
	if err != nil {
		t.Fatal(err)
	}
	if err := checkArtifacts(files); err != nil {
		t.Fatal(err)
	}

	files["paper.log"] = []byte("FandolSong-Regular\nMissing character: U+5B57")
	if err := checkArtifacts(files); err == nil {
		t.Fatal("accepted a compile with a missing glyph")
	}

	delete(artifacts, "synctex-edit.txt")
	if _, err := readArtifacts(packArtifacts(t, artifacts)); err == nil {
		t.Fatal("accepted an archive without reverse SyncTeX data")
	}
	artifacts["notes.txt"] = []byte("file outside the artifact list")
	if _, err := readArtifacts(packArtifacts(t, artifacts)); err == nil || !strings.Contains(err.Error(), "unexpected archive entry") {
		t.Fatalf("wanted unexpected entry error, got %v", err)
	}
}

func TestOutputCapDrainsInput(t *testing.T) {
	output := cappedOutput{remaining: 4}
	// os/exec forwards subprocess output with io.Copy. The cap must apply there too.
	input := io.LimitReader(strings.NewReader("synth"), 5)
	copied, err := io.Copy(&output, input)
	if err != nil || copied != int64(len("synth")) || output.buffer.String() != "synt" || !output.exceeded {
		t.Fatalf("cap failed, n=%d err=%v content=%q exceeded=%t", copied, err, output.buffer.String(), output.exceeded)
	}
	n, err := output.Write([]byte("rofic"))
	if err != nil || n != len("rofic") || output.buffer.String() != "synt" {
		t.Fatalf("overflow must be drained, n=%d err=%v content=%q", n, err, output.buffer.String())
	}
}

func packArtifacts(t *testing.T, artifacts map[string][]byte) []byte {
	t.Helper()
	var output bytes.Buffer
	writer := tar.NewWriter(&output)
	for name, content := range artifacts {
		if err := writer.WriteHeader(&tar.Header{Name: name, Size: int64(len(content)), Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write(content); err != nil {
			t.Fatal(err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatal(err)
	}
	return output.Bytes()
}
