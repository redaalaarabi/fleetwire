package telemetry

import (
	"context"
	"testing"
	"time"
)

// The service's semconv import must match the schema of the SDK's default
// resource, or every service with tracing on fails to start. An OpenTelemetry
// upgrade can move the SDK's schema without breaking the build.
func TestInitTracingBuildsItsResource(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Nothing listens here; the exporter only connects when it has spans.
	shutdown, err := InitTracing(ctx, "test", "http://127.0.0.1:1", 1)
	if err != nil {
		t.Fatal(err)
	}
	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}
