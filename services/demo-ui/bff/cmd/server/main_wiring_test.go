package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	bffrmq "tmf/services/demo-ui/bff/internal/transport/rabbitmq"
)

func TestUpgraderAllowsAnyOrigin(t *testing.T) {
	if !upgrader.CheckOrigin(httptest.NewRequest(http.MethodGet, "/ws/events", nil)) {
		t.Fatal("demo upgrader must allow every origin")
	}
}

func TestDefaultWrappers(t *testing.T) {
	// Consumer: the broker is unreachable, so the real constructor fails fast.
	if _, err := newConsumerFunc("amqp://guest:guest@127.0.0.1:1/", "x", "q"); err == nil {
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

	// /ws/events: successful upgrade with and without an id, and a failed
	// upgrade (plain GET).
	for _, q := range []string{"", "?id=client-1"} {
		c, _, err := websocket.DefaultDialer.Dial(wsURL+"/ws/events"+q, nil)
		if err != nil {
			t.Fatalf("dial events%s: %v", q, err)
		}
		_ = c.Close()
	}
	resp, err := http.Get(ts.URL + "/ws/events")
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("plain GET /ws/events = %d, want 400", resp.StatusCode)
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
