package pprof

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestMuxServesOnlyPprof(t *testing.T) {
	mux := newMux()
	get := func(path string) int {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		return rec.Code
	}

	for _, path := range []string{"/debug/pprof/", "/debug/pprof/cmdline", "/debug/pprof/heap"} {
		if code := get(path); code != http.StatusOK {
			t.Fatalf("%s = %d, want 200", path, code)
		}
	}
	if code := get("/metrics"); code != http.StatusNotFound {
		t.Fatalf("/metrics on pprof mux = %d, want 404", code)
	}
}
