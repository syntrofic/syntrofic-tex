package remotesync

import (
	"bytes"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestBoundedTransportCapsOversizedStreams(t *testing.T) {
	rt := boundedTransport{
		base: roundTripperFunc(func(*http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode:    http.StatusOK,
				ContentLength: maxRemoteGitTransferBytes + 1,
				Body:          io.NopCloser(strings.NewReader("too big")),
			}, nil
		}),
	}
	req, _ := http.NewRequest(http.MethodGet, "https://example.com/repo.git/info/refs", nil)
	if _, err := rt.RoundTrip(req); err == nil {
		t.Fatal("expected oversized Content-Length response to fail")
	}

	// Unknown Content-Length (-1) streaming past budget fails on Read.
	body := &boundedBody{
		ReadCloser: io.NopCloser(bytes.NewReader([]byte("123456"))),
		remaining:  5,
	}
	data, err := io.ReadAll(body)
	if err == nil || len(data) != 5 {
		t.Fatalf("expected stream cap error at 5 bytes, got len=%d err=%v", len(data), err)
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
