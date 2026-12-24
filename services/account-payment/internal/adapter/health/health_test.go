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

func TestLivenessIgnoresDependencies(t *testing.T) {
	h := New(func(context.Context) error { return errors.New("db down") }).Handler()
	code, body := get(t, h, "/healthz")
	if code != http.StatusOK || body["status"] != "UP" {
		t.Fatalf("liveness must stay up without dependencies, got %d %v", code, body)
	}
}

func TestReadinessDownWhenDatabaseDown(t *testing.T) {
	h := New(func(context.Context) error { return errors.New("db down") }).Handler()
	for _, path := range []string{"/readyz", "/health"} {
		code, body := get(t, h, path)
		details := body["details"].(map[string]any)
		if code != http.StatusServiceUnavailable || body["status"] != "DOWN" || details["database"] != "unreachable" {
			t.Fatalf("%s: got %d %v", path, code, body)
		}
	}
}

func TestReadinessUpWhenDatabaseAnswers(t *testing.T) {
	h := New(okPing).Handler()
	for _, path := range []string{"/readyz", "/health"} {
		code, body := get(t, h, path)
		details := body["details"].(map[string]any)
		if code != http.StatusOK || body["status"] != "UP" || details["database"] != "connected" {
			t.Fatalf("%s: got %d %v", path, code, body)
		}
		if _, ok := details["rabbitmq"]; ok {
			t.Fatalf("%s: the service has no broker, got %v", path, details)
		}
	}
}

func TestListenServesAndCloses(t *testing.T) {
	s, err := Listen("127.0.0.1:0", New(okPing).Handler())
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
	})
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
	})
	c.timeout = 20 * time.Millisecond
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
