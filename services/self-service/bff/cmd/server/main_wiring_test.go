package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	bffrmq "tmf/services/self-service/bff/internal/transport/rabbitmq"
)

func TestDefaultWrappers(t *testing.T) {
	// Consumer: the broker is unreachable, so the real constructor fails fast.
	if _, _, err := newConsumerFunc("amqp://guest:guest@127.0.0.1:1/", "x", "q"); err == nil {
		t.Error("expected a connection error from the default consumer constructor")
	}

	// Server: a server that was shut down refuses to listen, and Shutdown works.
	srv := &http.Server{Addr: "127.0.0.1:0"}
	if err := shutdownFunc(srv, context.Background()); err != nil {
		t.Fatalf("shutdown: %v", err)
	}
	if err := listenAndServeFunc(srv); err != http.ErrServerClosed {
		t.Fatalf("listenAndServe = %v, want ErrServerClosed", err)
	}

	// Debug consumer: a Client without a broker connection cannot subscribe
	// (nil connection); this only proves the default wrapper delegates.
	func() {
		defer func() { _ = recover() }()
		_ = startDebugConsumerFunc(bffrmq.NewDebugConsumer(&bffrmq.Client{}, nil), "tmf.events")
	}()
}

func TestRun_WebSocketRoutes(t *testing.T) {
	stubDeps(t)
	t.Setenv("WS_ALLOWED_ORIGINS", "http://localhost:5173, ")
	var handler http.Handler
	listening := make(chan bool)
	listenAndServeFunc = func(srv *http.Server) error {
		handler = srv.Handler
		listening <- true
		return http.ErrServerClosed
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	<-listening

	ts := httptest.NewServer(handler)
	defer ts.Close()
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http")

	dial := func(path, origin string, protocols ...string) (*http.Response, error) {
		d := websocket.Dialer{Subprotocols: protocols}
		h := http.Header{}
		if origin != "" {
			h.Set("Origin", origin)
		}
		c, resp, err := d.Dial(wsURL+path, h)
		if c != nil {
			_ = c.Close()
		}
		return resp, err
	}

	// /ws/events: token + allowed origin connect (the id query is ignored);
	// no token, a bad token and a foreign origin are rejected.
	if _, err := dial("/ws/events?id=mallory", "http://localhost:5173", "access_token.alice"); err != nil {
		t.Fatalf("authenticated dial: %v", err)
	}
	if resp, err := dial("/ws/events", ""); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("no token: %v %v, want 401", resp, err)
	}
	if resp, err := dial("/ws/events", "", "access_token.bad"); err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("bad token: %v %v, want 401", resp, err)
	}
	if resp, err := dial("/ws/events", "https://evil.example.com", "access_token.alice"); err == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("foreign origin: %v %v, want 403", resp, err)
	}
	if resp, err := dial("/ws/debug", "https://evil.example.com", "access_token.alice"); err == nil || resp.StatusCode != http.StatusForbidden {
		t.Errorf("debug foreign origin: %v %v, want 403", resp, err)
	}
	resp, err := http.Get(ts.URL + "/ws/events")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("plain GET /ws/events = %d, want 401", resp.StatusCode)
	}

	// /ws/debug: no token in the subprotocol is rejected.
	resp, err = http.Get(ts.URL + "/ws/debug")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("GET /ws/debug without token = %d, want 401", resp.StatusCode)
	}

	time.Sleep(10 * time.Millisecond)
	interruptSelf(t)
	if err := <-done; err != nil {
		t.Errorf("run() = %v", err)
	}
}

// The debug consumer ('#' bindings) is not started with the BFF: it starts when
// the first /ws/debug client connects.
func TestRun_DebugConsumerStartsOnFirstDebugClient(t *testing.T) {
	stubDeps(t)
	started := make(chan struct{}, 4)
	startDebugConsumerFunc = func(*bffrmq.DebugConsumer, string) error {
		started <- struct{}{}
		return nil
	}
	var handler http.Handler
	listening := make(chan bool)
	listenAndServeFunc = func(srv *http.Server) error {
		handler = srv.Handler
		listening <- true
		return http.ErrServerClosed
	}
	done := make(chan error, 1)
	go func() { done <- run() }()
	<-listening

	select {
	case <-started:
		t.Fatal("debug consumer started before any debug client connected")
	case <-time.After(100 * time.Millisecond):
	}

	ts := httptest.NewServer(handler)
	defer ts.Close()
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(ts.URL, "http")+"/ws/debug",
		http.Header{"Sec-Websocket-Protocol": {"tmf.v1, access_token.alice"}})
	if err != nil {
		t.Fatalf("dial /ws/debug: %v", err)
	}
	defer func() { _ = conn.Close() }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("debug consumer not started by the first debug client")
	}

	interruptSelf(t)
	if err := <-done; err != nil {
		t.Errorf("run() = %v", err)
	}
}
