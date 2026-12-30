package telemetry

import (
	"context"
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

func adminGet(t *testing.T, a *AdminServer, path string) (int, string) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+a.Addr()+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, string(b)
}

func startAdmin(t *testing.T, opts ...AdminOption) *AdminServer {
	t.Helper()
	a, err := NewAdminServer(t.Context(), "127.0.0.1:0", prometheus.NewRegistry(), nil, opts...)
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = a.Serve() }()
	t.Cleanup(func() { _ = a.Shutdown(context.WithoutCancel(t.Context())) })
	return a
}

// Profiles are off unless asked for: the admin listener is often published
// to a network, and a profile is not something to hand to whoever reaches it.
func TestAdminServesNoProfilesByDefault(t *testing.T) {
	a := startAdmin(t)
	for _, p := range []string{"/debug/pprof/", "/debug/pprof/heap", "/debug/pprof/profile?seconds=1"} {
		if code, _ := adminGet(t, a, p); code != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", p, code)
		}
	}
	if code, _ := adminGet(t, a, "/healthz"); code != http.StatusOK {
		t.Errorf("GET /healthz = %d", code)
	}
}

// A profile still being written must not hold up, or fail, a shutdown.
func TestShutdownCutsOffAProfile(t *testing.T) {
	started := make(chan struct{})
	a := startAdmin(t, WithProfiles(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	})))
	go func() {
		req, err := http.NewRequestWithContext(context.WithoutCancel(t.Context()), http.MethodGet, "http://"+a.Addr()+"/debug/pprof/profile", nil)
		if err != nil {
			return
		}
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	<-started
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	if err := a.Shutdown(ctx); err != nil {
		t.Fatalf("shutdown during a profile: %v", err)
	}
}
