package telemetry

import (
	"net/http"
	"net/http/httptest"
	"testing"

	_ "github.com/netboxlabs/diode/diode-server/pprof"
)

func TestPrometheusMuxIsolatesEndpoints(t *testing.T) {
	mux := newPrometheusMux()

	req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
	}

	for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET %s on prometheus mux status = %d, want 404", path, rec.Code)
		}
	}
}
