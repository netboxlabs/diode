package telemetry

import (
	"net/http"
	"net/http/httptest"
	_ "net/http/pprof" // registers pprof on http.DefaultServeMux, as in the services
	"testing"
)

func TestMetricsMuxDoesNotExposePprof(t *testing.T) {
	get := func(h http.Handler, path string) int {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}

	// Sanity check: the import above really does expose pprof on the default mux.
	if code := get(http.DefaultServeMux, "/debug/pprof/cmdline"); code != http.StatusOK {
		t.Fatalf("DefaultServeMux /debug/pprof/cmdline = %d, want 200", code)
	}

	mux := newMetricsMux()
	if code := get(mux, "/metrics"); code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200", code)
	}
	for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/heap"} {
		if code := get(mux, path); code != http.StatusNotFound {
			t.Fatalf("%s on metrics mux = %d, want 404", path, code)
		}
	}
}
