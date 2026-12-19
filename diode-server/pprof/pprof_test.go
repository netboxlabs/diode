package pprof

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestPprofMuxIsolatesEndpoints(t *testing.T) {
	mux := newPprofMux()

	for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s on pprof mux status = %d, want 200", path, rec.Code)
		}
	}

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("GET /metrics on pprof mux status = %d, want 404", rec.Code)
	}
}
