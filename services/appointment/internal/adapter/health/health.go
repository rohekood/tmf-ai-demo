// Package health serves the Kubernetes probe endpoints next to the REST API.
//
//	GET /healthz  liveness: 200 while the process answers HTTP. It checks no dependency, so a
//	              database outage never makes the orchestrator restart every pod.
//	GET /readyz   readiness: 200 only while the database answers a ping, 503 otherwise, with a
//	              JSON body naming the check.
//	GET /health   the same as /readyz (the path customer-management and party-management use).
package health

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"
)

// pingTimeout bounds the database ping so a hung database fails readiness instead of the probe.
const pingTimeout = 2 * time.Second

// Checker reports the readiness of the service's dependency, the database.
type Checker struct {
	ping func(ctx context.Context) error
	// timeout bounds the ping; New sets pingTimeout, tests shorten it.
	timeout time.Duration
}

// New returns a Checker over ping, which checks the database.
func New(ping func(ctx context.Context) error) *Checker {
	return &Checker{ping: ping, timeout: pingTimeout}
}

// Register mounts the three probe paths on mux.
func (c *Checker) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, map[string]any{"status": "UP"})
	})
	mux.HandleFunc("GET /readyz", c.ready)
	mux.HandleFunc("GET /health", c.ready)
}

func (c *Checker) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), c.timeout)
	defer cancel()
	if err := c.ping(ctx); err != nil {
		write(w, http.StatusServiceUnavailable, map[string]any{"status": "DOWN", "details": map[string]string{"database": "unreachable"}})
		return
	}
	write(w, http.StatusOK, map[string]any{"status": "UP", "details": map[string]string{"database": "connected"}})
}

func write(w http.ResponseWriter, code int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("failed to encode health response", "error", err)
	}
}
