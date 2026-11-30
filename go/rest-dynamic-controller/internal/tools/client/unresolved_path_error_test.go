package restclient

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Issue 1008: the refusal to send a request with an unresolved path parameter must be recognisable BY TYPE,
// so a caller can tell "nothing was sent" from a vendor failure without matching message text -- and the
// vendor failures must NOT be recognised, or a real transient would stop being retried.
func TestTheUnresolvedPathRefusalIsTypedAndSendsNothing(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	client := createTestClient(t)
	client.Server = srv.URL
	allowServer(t, client)

	// SUBJECT: the refusal.
	_, err := client.Call(context.Background(), srv.Client(), "/api/test/{id}",
		&RequestConfiguration{Method: "GET", Parameters: map[string]string{}})
	if err == nil {
		t.Fatal("SETUP: want a refusal for a path with no value for {id}, got no error")
	}
	if !IsUnresolvedPath(err) {
		t.Errorf("SUBJECT: IsUnresolvedPath(%v) = false; the refusal must be typed so callers classify it without matching text", err)
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("SUBJECT: %d request(s) reached the server; the refusal must happen before anything is sent", got)
	}

	// CONTROL, the transient that must still be retried: the same client against a 503. If this read as an
	// unresolved path the caller would stop retrying a real vendor failure.
	_, err503 := client.Call(context.Background(), srv.Client(), "/api/test/{id}",
		&RequestConfiguration{Method: "GET", Parameters: map[string]string{"id": "42"}})
	if err503 == nil {
		t.Fatal("SETUP: want an error from a 503 response, got none")
	}
	if hits.Load() != 1 {
		t.Fatalf("SETUP: the control request must reach the server exactly once, got %d", hits.Load())
	}
	if IsUnresolvedPath(err503) {
		t.Errorf("CONTROL: a 503 (%v) reads as an unresolved path, so a real transient would stop being retried", err503)
	}
	if IsUnresolvedPath(errors.New("dial tcp: connection refused")) || IsUnresolvedPath(nil) {
		t.Error("CONTROL: a transport error or nil reads as an unresolved path")
	}
}
