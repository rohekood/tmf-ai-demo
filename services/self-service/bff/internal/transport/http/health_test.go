package http

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestHealthRoutes(t *testing.T) {
	ready := true
	mux := http.NewServeMux()
	RegisterHealthRoutes(mux, func() bool { return ready })

	cases := []struct {
		name, method, path string
		ready              bool
		want               int
		body               string
	}{
		{"liveness ok", http.MethodGet, "/healthz", true, http.StatusOK, "ok"},
		{"liveness ignores broker", http.MethodGet, "/healthz", false, http.StatusOK, "ok"},
		{"readiness ok", http.MethodGet, "/readyz", true, http.StatusOK, "ok"},
		{"readiness not ready", http.MethodGet, "/readyz", false, http.StatusServiceUnavailable, "broker connection not ready"},
		{"readiness method", http.MethodPost, "/readyz", true, http.StatusMethodNotAllowed, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			ready = tc.ready
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
			if tc.body != "" && rec.Body.String() != tc.body {
				t.Fatalf("body = %q, want %q", rec.Body.String(), tc.body)
			}
		})
	}
}
