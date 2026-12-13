package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"

	"github.com/syntrofic/syntrofic-tex/backend/internal/buildinfo"
)

func TestVersionPrintsRevisionWithoutDatabase(t *testing.T) {
	t.Setenv("SYNTROFIC_TEX_DATABASE_URL", "")
	if buildinfo.Revision != "dev" {
		t.Fatalf("development revision = %q, want dev", buildinfo.Revision)
	}

	stdout := os.Stdout
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	os.Stdout = writer
	defer func() { os.Stdout = stdout }()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	runErr := run(context.Background(), []string{"version"}, logger)
	if closeErr := writer.Close(); closeErr != nil {
		t.Fatal(closeErr)
	}
	os.Stdout = stdout
	var output bytes.Buffer
	if _, err := io.Copy(&output, reader); err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatal(runErr)
	}
	if output.String() != "dev\n" {
		t.Fatalf("version output = %q", output.String())
	}
}

func TestUsageAndAllModeRequireDatabase(t *testing.T) {
	t.Setenv("SYNTROFIC_TEX_DATABASE_URL", "")
	t.Setenv("SYNTROFIC_TEX_EMBED_WORKER", "")
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	if !strings.Contains(usage, "|all|") {
		t.Fatalf("usage %q missing all subcommand", usage)
	}
	if err := run(context.Background(), []string{"all"}, logger); err == nil || !strings.Contains(err.Error(), "SYNTROFIC_TEX_DATABASE_URL") {
		t.Fatalf("all without DB got err=%v", err)
	}
	t.Setenv("SYNTROFIC_TEX_EMBED_WORKER", "true")
	if err := run(context.Background(), []string{"serve"}, logger); err == nil || !strings.Contains(err.Error(), "SYNTROFIC_TEX_DATABASE_URL") {
		t.Fatalf("serve with embed worker without DB got err=%v", err)
	}
}
