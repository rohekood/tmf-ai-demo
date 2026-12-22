package health

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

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
