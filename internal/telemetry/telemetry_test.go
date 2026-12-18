package telemetry

import (
	"context"
	"io"
	"log"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestExport checks that, with an endpoint set, Flush sends metrics and
// logs, including lines written through the standard log package.
//
// Keep this the only test that calls Setup with metrics on: the package's
// instruments come from the global meter, which binds to the first provider
// a process sets.
func TestExport(t *testing.T) {
	var mu sync.Mutex
	got := map[string]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path] += string(b)
		mu.Unlock()
	}))
	defer srv.Close()
	clearOTelEnv(t)
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", srv.URL)
	defer slog.SetDefault(slog.Default())
	defer log.SetOutput(log.Writer())

	ctx := context.Background()
	p, err := Setup(ctx, "pr-explainer-test")
	if err != nil {
		t.Fatal(err)
	}
	defer p.Shutdown(ctx)
	Run(ctx, "o/r", "posted", 3*time.Second)
	Claims(ctx, "o/r", 10, 2, 1, 1)
	done := Step(ctx, "o/r", "write")
	done()
	done() // the pipeline also defers it; the second call is a no-op
	log.Printf("hello from log %d", 42)
	slog.Info("hello from slog", "pr", 7)
	if err := p.Flush(ctx); err != nil {
		t.Fatal(err)
	}

	mu.Lock()
	defer mu.Unlock()
	// Bodies are protobuf; names and strings appear verbatim.
	for path, want := range map[string][]string{
		"/v1/metrics": {"prexplainer.runs", "prexplainer.claims", "prexplainer.step.duration", "pr-explainer-test", "posted"},
		"/v1/logs":    {"hello from log 42", "hello from slog", "pr-explainer-test"},
	} {
		for _, w := range want {
			if !strings.Contains(got[path], w) {
				t.Errorf("%s: missing %q", path, w)
			}
		}
	}
}

// clearOTelEnv unsets every inherited OTEL_* variable for the test, so a
// developer's real endpoints, headers or disable flags can't redirect or
// block the test's telemetry.
func clearOTelEnv(t *testing.T) {
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "OTEL_") {
			t.Setenv(k, "") // restores the old value when the test ends
			os.Unsetenv(k)
		}
	}
}

func TestDisabled(t *testing.T) {
	clearOTelEnv(t)
	for _, env := range []map[string]string{
		{},
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_SDK_DISABLED": "true"},
		{"OTEL_EXPORTER_OTLP_ENDPOINT": "http://x", "OTEL_METRICS_EXPORTER": "none", "OTEL_LOGS_EXPORTER": "none"},
	} {
		for _, k := range []string{"OTEL_EXPORTER_OTLP_ENDPOINT", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT", "OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "OTEL_SDK_DISABLED", "OTEL_METRICS_EXPORTER", "OTEL_LOGS_EXPORTER"} {
			t.Setenv(k, env[k])
		}
		if enabled("METRICS") || enabled("LOGS") {
			t.Errorf("enabled with %v", env)
		}
	}
	t.Setenv("OTEL_LOGS_EXPORTER", "")
	t.Setenv("OTEL_METRICS_EXPORTER", "")
	t.Setenv("OTEL_EXPORTER_OTLP_ENDPOINT", "")
	t.Setenv("OTEL_EXPORTER_OTLP_LOGS_ENDPOINT", "http://x/logs")
	if !enabled("LOGS") || enabled("METRICS") {
		t.Error("a logs-only endpoint should enable logs only")
	}
}
