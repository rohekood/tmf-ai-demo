package http

import (
	"net/http"
)

// RegisterHealthRoutes registers the unauthenticated probe endpoints:
//
//	GET /healthz  liveness: 200 while the process serves HTTP.
//	GET /readyz   readiness: 200 when ready() is true, 503 otherwise.
//
// The paths are outside /api, so the auth middleware does not gate them.
func RegisterHealthRoutes(mux *http.ServeMux, ready func() bool) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeProbe(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if !ready() {
			writeProbe(w, http.StatusServiceUnavailable, "broker connection not ready")
			return
		}
		writeProbe(w, http.StatusOK, "ok")
	})
}

func writeProbe(w http.ResponseWriter, status int, body string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}
