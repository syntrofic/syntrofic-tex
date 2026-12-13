package references

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestWriteLinkedErrorShapes(t *testing.T) {
	rec := httptest.NewRecorder()
	writeLinkedError(rec, errReconnect)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("errReconnect status = %d, want 400", rec.Code)
	}
	var relinkBody map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &relinkBody); err != nil || relinkBody["relink"] != true {
		t.Fatalf("errReconnect body = %s", rec.Body.String())
	}

	rec = httptest.NewRecorder()
	writeLinkedError(rec, errRateLimited)
	if rec.Code != http.StatusTooManyRequests {
		t.Fatalf("errRateLimited status = %d, want 429", rec.Code)
	}
	var rateBody map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &rateBody); err != nil || rateBody["message"] != "rate_limited" {
		t.Fatalf("errRateLimited body = %s", rec.Body.String())
	}
}

func TestProviderRequestReturnsRateLimitedOn429(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(srv.Close)

	_, _, err := providerRequest(t.Context(), srv.Client(), http.MethodGet, srv.URL, http.Header{}, 1024)
	if err != errRateLimited {
		t.Fatalf("got %v, want errRateLimited", err)
	}
}
