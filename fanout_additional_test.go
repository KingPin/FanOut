package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// TestMultiplexNoGetBody ensures multiplex can handle requests without GetBody.
func TestMultiplexNoGetBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer server.Close()

	srv, _, _ := newTestServer(t, map[string]string{
		"TARGETS": server.URL,
	})

	// Wrap in io.NopCloser so GetBody stays nil, matching real net/http inbound requests.
	req, err := http.NewRequest(http.MethodPost, "/fanout", io.NopCloser(strings.NewReader("hello")))
	if err != nil {
		t.Fatalf("Failed to create request: %v", err)
	}
	req.Header.Set("Content-Type", "text/plain")

	w := httptest.NewRecorder()
	srv.Handler().ServeHTTP(w, req)

	resp := w.Result()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("Expected 200 OK from multiplex, got %d", resp.StatusCode)
	}
	var results []Response
	if err := json.NewDecoder(resp.Body).Decode(&results); err != nil {
		t.Fatalf("Failed to decode multiplex response: %v", err)
	}
	if len(results) == 0 || results[0].Status != http.StatusOK {
		t.Fatalf("Unexpected target response: %v", results)
	}
}

// fakeNetErr implements net.Error for testing.
type fakeNetErr struct{ msg string }

func (f fakeNetErr) Error() string   { return f.msg }
func (f fakeNetErr) Timeout() bool   { return true }
func (f fakeNetErr) Temporary() bool { return false }

func TestIsRetryableError_NetError(t *testing.T) {
	err := fakeNetErr{"timeout"}
	if !isRetryableError(err) {
		t.Errorf("expected fakeNetErr to be retryable")
	}
}
