package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRunFlagsEnvAndReadMapping(t *testing.T) {
	var out bytes.Buffer
	if err := run(t.Context(), []string{"-help"}, &out); err != nil {
		t.Fatalf("run(-help) = %v, want nil", err)
	}

	if err := run(t.Context(), []string{}, &out); err == nil {
		t.Fatal("expected missing flags error")
	}

	var ids projectIDs
	if err := ids.Set("p1"); err != nil || ids.Set("p2") != nil || ids.String() != "[p1 p2]" {
		t.Fatalf("unexpected projectIDs flag behavior: %q", ids.String())
	}

	t.Setenv("SYNTROFIC_TEX_OIDC_ISSUER", "")
	t.Setenv("SYNTROFIC_TEX_SOURCE_MONGO_URI", "")
	t.Setenv("SYNTROFIC_TEX_DATABASE_URL", "")
	if err := run(t.Context(), []string{"-source", "src", "-data", t.TempDir(), "-users", "u.json"}, &out); err == nil {
		t.Fatal("expected missing environment variables error")
	}

	dir := t.TempDir()
	validPath := filepath.Join(dir, "users.json")
	if err := os.WriteFile(validPath, []byte(`{"0123456789abcdef01234567":"fedcba9876543210fedcba98"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	mapping, err := readMapping(validPath)
	if err != nil || mapping["0123456789abcdef01234567"] != "fedcba9876543210fedcba98" {
		t.Fatalf("readMapping valid = (%v, %v)", mapping, err)
	}

	for name, content := range map[string]string{
		"dup.json":      `{"a":"1","a":"2"}`,
		"array.json":    `["a"]`,
		"trailing.json": `{"a":"1"}{}`,
		"badval.json":   `{"a":123}`,
	} {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readMapping(p); err == nil {
			t.Fatalf("readMapping(%s) succeeded unexpectedly", name)
		}
	}

	t.Setenv("SYNTROFIC_TEX_OIDC_ISSUER", "http://localhost:8000")
	t.Setenv("SYNTROFIC_TEX_SOURCE_MONGO_URI", "mongodb://127.0.0.1:1")
	t.Setenv("SYNTROFIC_TEX_DATABASE_URL", "postgres://127.0.0.1:1/db")
	t.Setenv("SYNTROFIC_TEX_SOURCE_HISTORY_POSTGRES_URL", "")
	err = run(t.Context(), []string{"-source", "src", "-data", dir, "-users", validPath, "-postgres-history-authors", validPath}, &out)
	if err == nil || !strings.Contains(err.Error(), "SYNTROFIC_TEX_SOURCE_HISTORY_POSTGRES_URL") {
		t.Fatalf("expected history postgres URL error, got %v", err)
	}
}
