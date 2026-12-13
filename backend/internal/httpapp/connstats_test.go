package httpapp

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCountsRealHTTPAndKeepaliveSockets(t *testing.T) {
	tracker := NewConnTracker()
	duringRequest := make(chan []ConnGroup, 1)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		duringRequest <- tracker.Snapshot(0)
		_, _ = io.WriteString(w, "fixture")
	}))
	server.Config.ConnState = tracker.ConnState
	server.Start()
	defer server.Close()

	client := tracker.HTTPClient(ClientReferences, nil)
	if client == nil {
		t.Fatal("the default HTTP transport was not tracked")
	}
	defer client.CloseIdleConnections()
	response, err := client.Get(server.URL + "/private-request?token=local-placeholder")
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(io.Discard, response.Body)
	response.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	active := <-duringRequest
	if len(active) != 3 || active[0].Total != 1 || active[0].Details[1] != "Active : 1" || active[2].Total != 1 {
		t.Fatalf("live socket counts = %+v", active)
	}
	for _, group := range active {
		if strings.Contains(group.Label, "local-placeholder") || strings.Contains(group.Label, server.Listener.Addr().String()) {
			t.Fatalf("connection group exposed diagnostic data: %+v", group)
		}
	}

	waitFor := func(want int64) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for {
			snapshot := tracker.Snapshot(0)
			if snapshot[0].Total == want && snapshot[2].Total == want &&
				(want == 0 || snapshot[0].Details[2] == "Idle : 1") {
				return
			}
			if time.Now().After(deadline) {
				t.Fatalf("socket counts after state transition = %+v", snapshot)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	waitFor(1)
	client.CloseIdleConnections()
	waitFor(0)
}

func TestCustomTransportIsKept(t *testing.T) {
	tracker := NewConnTracker()
	client := &http.Client{Transport: &http.Transport{}}
	if tracked := tracker.HTTPClient(ClientCasdoor, client); tracked != client {
		t.Fatal("instrumentation replaced a custom client")
	}
	if groups := tracker.Snapshot(0); len(groups) != 2 {
		t.Fatalf("untracked client was reported: %+v", groups)
	}

	var nilTracker *ConnTracker
	nilTracker.ConnState(nil, http.StateNew)
	if fallback := nilTracker.HTTPClient(ClientCasdoor, nil); fallback == nil {
		t.Fatal("nil Tracker.HTTPClient(group, nil) returned nil *http.Client")
	}
}
