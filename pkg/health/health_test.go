package health

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

func get(t *testing.T, h http.Handler, path string) (int, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q is not JSON: %v", rec.Body.String(), err)
	}
	return rec.Code, body
}

func okPing(context.Context) error { return nil }

func noConn() *amqp.Connection { return nil }

func TestLivenessIgnoresDependencies(t *testing.T) {
	h := New(func(context.Context) error { return errors.New("db down") }, noConn).Handler()
	code, body := get(t, h, "/healthz")
	if code != http.StatusOK || body["status"] != "UP" {
		t.Fatalf("liveness must stay up without dependencies, got %d %v", code, body)
	}
}

func TestReadinessDownWhenDatabaseDown(t *testing.T) {
	h := New(func(context.Context) error { return errors.New("db down") }, noConn).Handler()
	for _, path := range []string{"/readyz", "/health"} {
		code, body := get(t, h, path)
		details := body["details"].(map[string]any)
		if code != http.StatusServiceUnavailable || body["status"] != "DOWN" || details["database"] != "unreachable" {
			t.Fatalf("%s: got %d %v", path, code, body)
		}
	}
}

func TestReadinessDownWhenBrokerConnectionMissing(t *testing.T) {
	h := New(okPing, noConn).Handler()
	code, body := get(t, h, "/readyz")
	details := body["details"].(map[string]any)
	if code != http.StatusServiceUnavailable || details["rabbitmq"] != "disconnected" || details["database"] != "connected" {
		t.Fatalf("got %d %v", code, body)
	}
}

func TestReadinessUpWithOpenConnection(t *testing.T) {
	// A zero Connection reports itself open (IsClosed is false until Close ran).
	h := New(okPing, func() *amqp.Connection { return &amqp.Connection{} }).Handler()
	code, body := get(t, h, "/readyz")
	if code != http.StatusOK || body["status"] != "UP" {
		t.Fatalf("got %d %v", code, body)
	}
}

func TestListenServesAndCloses(t *testing.T) {
	s, err := Listen("127.0.0.1:0", New(okPing, noConn).Handler())
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.Get("http://" + s.Addr() + "/healthz")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("got %d", resp.StatusCode)
	}
	s.Close()
	if _, err := http.Get("http://" + s.Addr() + "/healthz"); err == nil {
		t.Fatal("server still answers after Close")
	}
}

func TestListenFailsWhenAddressTaken(t *testing.T) {
	s, err := Listen("127.0.0.1:0", http.NewServeMux())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if _, err := Listen(s.Addr(), http.NewServeMux()); err == nil {
		t.Fatal("expected an address-in-use error")
	}
}

type failWriter struct{ http.ResponseWriter }

func (failWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestWriteLogsEncodeFailure(t *testing.T) {
	write(failWriter{httptest.NewRecorder()}, http.StatusOK, map[string]any{"status": "UP"})
}

func TestServeLogsFailureOtherThanShutdown(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close()
	// Serve on a closed listener fails at once; serve logs it and returns.
	(&Server{srv: &http.Server{Handler: http.NewServeMux()}, ln: ln}).serve()
}

func TestReadinessDownWhenBrokerConnectionClosed(t *testing.T) {
	// A closed *amqp.Connection must read as disconnected even though the pointer is non-nil
	// (the supervisor keeps handing out the old connection while it reconnects).
	closed := dialFakeBroker(t)
	if err := closed.Close(); err != nil {
		t.Fatal(err)
	}
	if !closed.IsClosed() {
		t.Fatal("test setup: connection should be closed")
	}
	h := New(okPing, func() *amqp.Connection { return closed }).Handler()
	code, body := get(t, h, "/readyz")
	details := body["details"].(map[string]any)
	if code != http.StatusServiceUnavailable || body["status"] != "DOWN" || details["rabbitmq"] != "disconnected" {
		t.Fatalf("got %d %v", code, body)
	}
}

func TestPingTimeoutDefaultIsTwoSeconds(t *testing.T) {
	if pingTimeout != 2*time.Second {
		t.Fatalf("pingTimeout = %v, want 2s", pingTimeout)
	}
	var deadline time.Time
	c := New(func(ctx context.Context) error {
		dl, ok := ctx.Deadline()
		if !ok {
			t.Error("the database ping runs without a deadline")
		}
		deadline = dl
		return nil
	}, noConn)
	// The deadline is taken from a clock read between start and end, so it must lie in
	// [start+2s, end+2s] however long the scheduler stalls the request.
	start := time.Now()
	get(t, c.Handler(), "/readyz")
	end := time.Now()
	if deadline.Before(start.Add(pingTimeout)) || deadline.After(end.Add(pingTimeout)) {
		t.Fatalf("ping deadline %v after start, want 2s (window %v)", deadline.Sub(start), end.Sub(start))
	}
}

func TestReadinessBoundsAHungDatabasePing(t *testing.T) {
	c := New(func(ctx context.Context) error {
		<-ctx.Done() // a hung database: only the deadline releases the ping
		return ctx.Err()
	}, noConn)
	c.timeout = 20 * time.Millisecond
	// Safety net so a missing timeout fails the test instead of hanging it.
	// The guard is far above the 20ms timeout so host load cannot trip it; a missing timeout
	// leaves the ping blocked until the guard expires.
	guard, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rec := httptest.NewRecorder()
	c.Handler().ServeHTTP(rec, httptest.NewRequestWithContext(guard, http.MethodGet, "/readyz", nil))
	if guard.Err() != nil {
		t.Fatal("readiness was held until the guard expired, the ping timeout did not bound it")
	}
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "unreachable") {
		t.Fatalf("got %d %s", rec.Code, rec.Body.String())
	}
}

func TestLivenessDownWhenConsumersStopped(t *testing.T) {
	healthy := false
	h := New(okPing, noConn).WithConsumers(func() bool { return healthy }).Handler()
	code, body := get(t, h, "/healthz")
	details := body["details"].(map[string]any)
	if code != http.StatusServiceUnavailable || body["status"] != "DOWN" || details["consumers"] != "stopped" {
		t.Fatalf("a stopped consumer must fail liveness, got %d %v", code, body)
	}
	healthy = true
	if code, body = get(t, h, "/healthz"); code != http.StatusOK || body["status"] != "UP" {
		t.Fatalf("running consumers keep liveness up, got %d %v", code, body)
	}
}

func TestReadinessReportsConsumers(t *testing.T) {
	open := func() *amqp.Connection { return &amqp.Connection{} }
	healthy := false
	h := New(okPing, open).WithConsumers(func() bool { return healthy }).Handler()
	code, body := get(t, h, "/readyz")
	details := body["details"].(map[string]any)
	if code != http.StatusServiceUnavailable || body["status"] != "DOWN" || details["consumers"] != "stopped" || details["rabbitmq"] != "connected" {
		t.Fatalf("stopped consumers must fail readiness, got %d %v", code, body)
	}
	healthy = true
	code, body = get(t, h, "/readyz")
	details = body["details"].(map[string]any)
	if code != http.StatusOK || details["consumers"] != "running" {
		t.Fatalf("got %d %v", code, body)
	}
}

func TestReadinessOmitsConsumersWhenNotConfigured(t *testing.T) {
	_, body := get(t, New(okPing, noConn).Handler(), "/readyz")
	if _, ok := body["details"].(map[string]any)["consumers"]; ok {
		t.Fatalf("no consumers check configured, got %v", body)
	}
}
