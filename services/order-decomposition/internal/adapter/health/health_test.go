package health

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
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

// dialFakeBroker returns a live *amqp.Connection to an in-process server that speaks just
// the connection handshake and acknowledges connection.close, so a test can close it.
func dialFakeBroker(t *testing.T) *amqp.Connection {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		serveHandshake(c)
	}()
	conn, err := amqp.Dial("amqp://" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return conn
}

// methodFrame encodes a method frame on channel 0 for the given class, method and arguments.
func methodFrame(class, method uint16, args []byte) []byte {
	payload := binary.BigEndian.AppendUint16(nil, class)
	payload = binary.BigEndian.AppendUint16(payload, method)
	payload = append(payload, args...)
	frame := []byte{1, 0, 0}
	frame = binary.BigEndian.AppendUint32(frame, uint32(len(payload)))
	frame = append(frame, payload...)
	return append(frame, 0xCE)
}

func readFrame(r io.Reader) error {
	hdr := make([]byte, 7)
	if _, err := io.ReadFull(r, hdr); err != nil {
		return err
	}
	_, err := io.ReadFull(r, make([]byte, binary.BigEndian.Uint32(hdr[3:])+1))
	return err
}

func longStr(s string) []byte {
	return append(binary.BigEndian.AppendUint32(nil, uint32(len(s))), s...)
}

func serveHandshake(c net.Conn) {
	if _, err := io.ReadFull(c, make([]byte, 8)); err != nil { // protocol header
		return
	}
	start := append([]byte{0, 9}, longStr("")...) // version 0-9, empty server properties
	start = append(start, longStr("PLAIN")...)
	start = append(start, longStr("en_US")...)
	tune := binary.BigEndian.AppendUint16(nil, 0) // channel-max
	tune = binary.BigEndian.AppendUint32(tune, 131072)
	tune = binary.BigEndian.AppendUint16(tune, 0) // heartbeat
	steps := []struct {
		reply []byte
		reads int
	}{
		{methodFrame(10, 10, start), 1},     // connection.start, read start-ok
		{methodFrame(10, 30, tune), 2},      // connection.tune, read tune-ok and open
		{methodFrame(10, 41, []byte{0}), 1}, // connection.open-ok, read connection.close
		{methodFrame(10, 51, nil), 0},       // connection.close-ok
	}
	for _, st := range steps {
		if _, err := c.Write(st.reply); err != nil {
			return
		}
		for range st.reads {
			if err := readFrame(c); err != nil {
				return
			}
		}
	}
}
