package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jfroy/immich-skylight/internal/httpx"
)

// A model-pool router holds a request (no headers) while it loads a model,
// for up to its swap budget. The inference transport must not give up
// before the client/stage timeout.
func TestInferenceTransportWaitsForHeldRequests(t *testing.T) {
	old := httpx.DefaultResponseHeaderTimeout
	httpx.DefaultResponseHeaderTimeout = 50 * time.Millisecond
	defer func() { httpx.DefaultResponseHeaderTimeout = old }()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(300 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	c := &http.Client{Transport: inferenceTransport(nil, "guard"), Timeout: 5 * time.Second}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("held request failed before the client timeout: %v", err)
	}
	resp.Body.Close()
}
