package blobstore

import (
	"bytes"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestMemoryRoundTrip(t *testing.T) {
	ctx := t.Context()
	mem := &Memory{}
	store := NewMemory(mem)
	const key = "12345678-1234-4abc-8abc-123456789abc"
	original := []byte{0x89, 'P', 'N', 'G', 1, 2, 3, 4}
	id, err := store.Save(ctx, key, "figure.png", original)
	if err != nil || id != key {
		t.Fatalf("save: id=%s err=%v", id, err)
	}
	got, err := store.ReadPrivate(ctx, id)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("read: %v %#v", err, got)
	}
	if err := store.Remove(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadPrivate(ctx, id); err != ErrUnavailable {
		t.Fatalf("expected missing object, got %v", err)
	}
}

func TestMemoryRejectsLargeImage(t *testing.T) {
	_, err := NewMemory(&Memory{}).Save(t.Context(), "12345678-1234-4abc-8abc-123456789abc", "huge.png", make([]byte, MaxImageBytes+1))
	if err != ErrRejected {
		t.Fatalf("got %v", err)
	}
}

func TestDirectoryPersistsOriginalBytes(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := NewDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	original := []byte("plain-image-bytes")
	id, err := store.Save(ctx, "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee", "a.bin", original)
	if err != nil {
		t.Fatal(err)
	}
	disk, err := os.ReadFile(filepath.Join(dir, id))
	if err != nil || !bytes.Equal(disk, original) {
		t.Fatalf("directory did not keep original bytes: %v", err)
	}
	reopened, err := NewDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, err := reopened.ReadPrivate(ctx, id)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("reopened store lost bytes: %v", err)
	}
}

func TestCASDirectoryDeduplicationAndReadSeeker(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	store, err := NewDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	payload := []byte("%PDF-1.7\ncas-content")
	key, err := store.SaveCAS(ctx, payload)
	if err != nil {
		t.Fatal(err)
	}
	if !IsSHA256Key(key) {
		t.Fatalf("expected 64-hex sha256 key, got %q", key)
	}
	expectedPath := filepath.Join(dir, "cas", key[:2], key[2:4], key)
	if _, err := os.Stat(expectedPath); err != nil {
		t.Fatalf("expected sharded CAS file at %s: %v", expectedPath, err)
	}
	key2, err := store.SaveCAS(ctx, payload)
	if err != nil || key2 != key {
		t.Fatalf("deduplicated SaveCAS = (%q, %v)", key2, err)
	}
	rc, size, ok, err := store.OpenReadSeeker(ctx, key)
	if err != nil || !ok || size != int64(len(payload)) {
		t.Fatalf("OpenReadSeeker = (%v, %d, %v)", err, size, ok)
	}
	defer rc.Close()
	got, err := io.ReadAll(rc)
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("ReadSeeker payload = %q, err=%v", got, err)
	}
	gotCAS, err := store.ReadCAS(ctx, key)
	if err != nil || !bytes.Equal(gotCAS, payload) {
		t.Fatalf("ReadCAS failed: %v", err)
	}
	if err := store.Remove(ctx, key); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadCAS(ctx, key); err != ErrUnavailable {
		t.Fatalf("expected missing CAS after Remove, got %v", err)
	}
}

func TestS3RoundTripAndSignature(t *testing.T) {
	ctx := t.Context()
	objects := map[string][]byte{}
	var sawAuth, sawPath string
	var puts, heads int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		sawAuth = r.Header.Get("Authorization")
		switch r.Method {
		case http.MethodPut:
			puts++
			data, _ := io.ReadAll(r.Body)
			objects[r.URL.Path] = data
			w.WriteHeader(http.StatusOK)
		case http.MethodHead:
			heads++
			data, ok := objects[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(data)))
			w.WriteHeader(http.StatusOK)
		case http.MethodGet:
			data, ok := objects[r.URL.Path]
			if !ok {
				http.NotFound(w, r)
				return
			}
			_, _ = w.Write(data)
		case http.MethodDelete:
			delete(objects, r.URL.Path)
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	store, err := NewS3(S3Config{
		Endpoint:  server.URL,
		Region:    "us-east-1",
		Bucket:    "media",
		Prefix:    "syntrofic-tex/",
		AccessKey: "test-access",
		SecretKey: "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	backend := store.backend.(*s3Backend)
	backend.now = func() time.Time { return time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC) }
	original := []byte{0xff, 0xd8, 0xff, 0, 1, 2, 3}
	id, err := store.Save(ctx, "bbbbbbbb-cccc-4ddd-8eee-ffffffffffff", "photo.jpg", original)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sawAuth, "AWS4-HMAC-SHA256 Credential=test-access/20261204/us-east-1/s3/aws4_request, ") {
		t.Fatalf("unexpected authorization %q", sawAuth)
	}
	if sawPath != "/media/syntrofic-tex/"+id {
		t.Fatalf("path %s", sawPath)
	}
	got, err := store.ReadPrivate(ctx, id)
	if err != nil || !bytes.Equal(got, original) {
		t.Fatalf("s3 read: %v %#v", err, got)
	}
	if err := store.Remove(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ReadPrivate(ctx, id); err != ErrUnavailable {
		t.Fatalf("expected missing after delete, got %v", err)
	}

	// Verify CAS uses cas/<sha256> prefix and deduplicates repeat uploads.
	casBytes := []byte("cas-s3-payload")
	casKey, err := store.SaveCAS(ctx, casBytes)
	if err != nil || puts != 2 {
		t.Fatalf("SaveCAS = (%q, %v), puts=%d", casKey, err, puts)
	}
	if _, err := os.Stat(casKey); err == nil {
		t.Fatal("unexpected local file")
	}
	if _, ok := objects["/media/syntrofic-tex/cas/"+casKey]; !ok {
		t.Fatalf("missing S3 CAS key /media/syntrofic-tex/cas/%s", casKey)
	}
	if _, err := store.SaveCAS(ctx, casBytes); err != nil || puts != 2 || heads != 1 {
		t.Fatalf("expected in-memory S3 CAS dedup (puts=%d heads=%d): %v", puts, heads, err)
	}
}

func TestS3PathPrefixedEndpoint(t *testing.T) {
	ctx := t.Context()
	var sawAuth, sawPath, sawDate, sawHash string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawPath = r.URL.Path
		sawAuth = r.Header.Get("Authorization")
		sawDate = r.Header.Get("x-amz-date")
		sawHash = r.Header.Get("x-amz-content-sha256")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(server.Close)

	store, err := NewS3(S3Config{
		Endpoint:  server.URL + "/s3-proxy/",
		Region:    "us-east-1",
		Bucket:    "media",
		Prefix:    "syntrofic-tex/",
		AccessKey: "test-access",
		SecretKey: "test-secret",
	})
	if err != nil {
		t.Fatal(err)
	}
	backend := store.backend.(*s3Backend)
	backend.now = func() time.Time { return time.Date(2026, 12, 13, 0, 0, 0, 0, time.UTC) }

	payload := []byte("prefixed-image-bytes")
	id, err := store.Save(ctx, "dddddddd-eeee-4fff-8000-111111111111", "fig.png", payload)
	if err != nil {
		t.Fatal(err)
	}
	wantPath := "/s3-proxy/media/syntrofic-tex/" + id
	if sawPath != wantPath {
		t.Fatalf("got path %q, want %q", sawPath, wantPath)
	}
	canonical := strings.Join([]string{
		http.MethodPut,
		wantPath,
		"",
		"host:" + backend.host,
		"x-amz-content-sha256:" + sawHash,
		"x-amz-date:" + sawDate,
		"",
		"host;x-amz-content-sha256;x-amz-date",
		sawHash,
	}, "\n")
	scope := "20261213/us-east-1/s3/aws4_request"
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", sawDate, scope, sha256Hex([]byte(canonical))}, "\n")
	signing := []byte("AWS4test-secret")
	for _, part := range []string{"20261213", "us-east-1", "s3", "aws4_request"} {
		signing = hmacSHA256(signing, []byte(part))
	}
	wantSig := "Signature=" + hex.EncodeToString(hmacSHA256(signing, []byte(toSign)))
	if !strings.Contains(sawAuth, wantSig) {
		t.Fatalf("signature mismatch: auth=%q, want %q", sawAuth, wantSig)
	}
}

func TestFromEnv(t *testing.T) {
	t.Setenv("SYNTROFIC_TEX_S3_ENDPOINT", "")
	t.Setenv("SYNTROFIC_TEX_S3_BUCKET", "")
	t.Setenv("SYNTROFIC_TEX_S3_ACCESS_KEY_ID", "")
	t.Setenv("SYNTROFIC_TEX_S3_SECRET_ACCESS_KEY", "")
	t.Setenv("SYNTROFIC_TEX_S3_ACCESS_KEY_ID_FILE", "")
	t.Setenv("SYNTROFIC_TEX_S3_SECRET_ACCESS_KEY_FILE", "")
	t.Setenv("SYNTROFIC_TEX_BLOB_STORE_DIR", "")
	t.Setenv("SYNTROFIC_TEX_IMAGE_STORE_DIR", "")

	store, err := FromEnv()
	if err != nil || store != nil {
		t.Fatalf("empty env: %v %#v", err, store)
	}

	t.Setenv("SYNTROFIC_TEX_S3_ENDPOINT", "http://127.0.0.1:18190")
	store, err = FromEnv()
	if err == nil || store != nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("partial s3: %v %#v", err, store)
	}

	dir := t.TempDir()
	t.Setenv("SYNTROFIC_TEX_S3_ENDPOINT", "")
	t.Setenv("SYNTROFIC_TEX_IMAGE_STORE_DIR", dir)
	store, err = FromEnv()
	if err != nil || store == nil {
		t.Fatalf("dir store: %v", err)
	}
	id, err := store.Save(t.Context(), "cccccccc-dddd-4eee-8fff-000000000000", "a.png", []byte("x"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, id)); err != nil {
		t.Fatal(err)
	}
	if got, err := store.ReadPrivate(t.Context(), id); err != nil || string(got) != "x" {
		t.Fatalf("directory ReadPrivate = (%q, %v)", got, err)
	}
	if err := store.Remove(t.Context(), id); err != nil {
		t.Fatalf("directory Remove = %v", err)
	}
	if _, err := store.ReadPrivate(t.Context(), id); err == nil {
		t.Fatal("expected ReadPrivate after Remove to fail")
	}

	keyFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(keyFile, []byte("file-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SYNTROFIC_TEX_IMAGE_STORE_DIR", "")
	t.Setenv("SYNTROFIC_TEX_S3_ENDPOINT", "http://127.0.0.1:18190")
	t.Setenv("SYNTROFIC_TEX_S3_BUCKET", "media")
	t.Setenv("SYNTROFIC_TEX_S3_ACCESS_KEY_ID", "ak")
	t.Setenv("SYNTROFIC_TEX_S3_SECRET_ACCESS_KEY_FILE", keyFile)
	store, err = FromEnv()
	if err != nil || store == nil {
		t.Fatalf("s3 from file: %v", err)
	}
	backend := store.backend.(*s3Backend)
	if backend.secretKey != "file-secret" || backend.prefix != "syntrofic-tex/" {
		t.Fatalf("unexpected config prefix=%q", backend.prefix)
	}
}
