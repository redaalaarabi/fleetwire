package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// Only the bridge and ingest may carry the profile handlers. Importing
// net/http/pprof anywhere in this binary would register them, the command
// line included, on http.DefaultServeMux.
func TestNoProfileHandlers(t *testing.T) {
	for _, p := range []string{"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/heap"} {
		if _, pattern := http.DefaultServeMux.Handler(httptest.NewRequestWithContext(t.Context(), http.MethodGet, p, nil)); pattern != "" {
			t.Errorf("%s is registered as %q", p, pattern)
		}
	}
}
