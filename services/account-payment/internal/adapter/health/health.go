// Package health serves the Kubernetes probe endpoints of a service that has no other HTTP
// surface.
//
//	GET /healthz  liveness: 200 while the process answers HTTP. It checks no dependency, so a
//	              database or broker outage never makes the orchestrator restart every pod.
//	GET /readyz   readiness: 200 only while the database answers a ping, 503 otherwise, with a
//	              JSON body naming the check.
//	GET /health   the same as /readyz (the path customer-management and party-management use).
//
// The service uses no broker (it neither consumes nor publishes events), so the database is the
// only dependency.
package health

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// pingTimeout bounds the database ping so a hung database fails readiness instead of the probe.
const pingTimeout = 2 * time.Second

// shutdownTimeout bounds the graceful stop of the probe server.
const shutdownTimeout = 5 * time.Second

// Checker reports the readiness of a service's dependencies.
type Checker struct {
	ping func(ctx context.Context) error
	// timeout bounds the database ping; New sets pingTimeout, tests shorten it.
	timeout time.Duration
}

// New returns a Checker; ping checks the database.
func New(ping func(ctx context.Context) error) *Checker {
	return &Checker{ping: ping, timeout: pingTimeout}
}

// Handler serves the three probe paths.
func (c *Checker) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		write(w, http.StatusOK, map[string]any{"status": "UP"})
	})
	mux.HandleFunc("GET /readyz", c.ready)
	mux.HandleFunc("GET /health", c.ready)
	return mux
}

func (c *Checker) ready(w http.ResponseWriter, r *http.Request) {
	status, code := "UP", http.StatusOK
	details := map[string]string{"database": "connected"}

	ctx, cancel := context.WithTimeout(r.Context(), c.timeout)
	defer cancel()
	if err := c.ping(ctx); err != nil {
		status, code = "DOWN", http.StatusServiceUnavailable
		details["database"] = "unreachable"
	}
	write(w, code, map[string]any{"status": status, "details": details})
}

func write(w http.ResponseWriter, code int, body map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("failed to encode health response", "error", err)
	}
}

// Server is a running probe server.
type Server struct {
	srv *http.Server
	ln  net.Listener
}

// Listen binds addr and serves h in the background. Binding happens before it returns, so an
// address that is taken fails startup instead of leaving a service the orchestrator can never
// probe.
func Listen(addr string, h http.Handler) (*Server, error) {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, err
	}
	s := &Server{srv: &http.Server{Handler: h, ReadHeaderTimeout: 5 * time.Second}, ln: ln}
	go s.serve()
	return s, nil
}

func (s *Server) serve() {
	if err := s.srv.Serve(s.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
		slog.Error("health server failed", "error", err)
	}
}

// Addr is the address the server listens on.
func (s *Server) Addr() string { return s.ln.Addr().String() }

// Close drains in-flight probes and stops the server.
func (s *Server) Close() {
	ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	_ = s.srv.Shutdown(ctx)
}
