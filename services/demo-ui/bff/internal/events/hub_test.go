package events

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"tmf/pkg/rabbitmq"

	"github.com/gorilla/websocket"
)

type mockConsumer struct {
	topic        string
	handler      rabbitmq.ConsumerHandler
	subscribeErr error
}

func (m *mockConsumer) Subscribe(topic string, handler rabbitmq.ConsumerHandler) error {
	m.topic = topic
	m.handler = handler
	return m.subscribeErr
}

func (m *mockConsumer) Close() error {
	return nil
}

func TestHub(t *testing.T) {
	h := NewHub()

	var upgrader = websocket.Upgrader{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			_, _, err := c.ReadMessage()
			if err != nil {
				break
			}
		}
	}))
	defer s.Close()

	url := "ws" + strings.TrimPrefix(s.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial err: %v", err)
	}
	defer func() { _ = conn.Close() }()

	h.Register("test-correlation-id", conn)
	h.mu.RLock()
	if _, ok := h.clients["test-correlation-id"]; !ok {
		t.Error("expected client to be registered")
	}
	h.mu.RUnlock()

	h.Unregister("test-correlation-id", conn)
	h.mu.RLock()
	if _, ok := h.clients["test-correlation-id"]; ok {
		t.Error("expected client to be unregistered")
	}
	h.mu.RUnlock()
	h.Unregister("test-correlation-id", conn)

	h.Register("test-correlation-id", conn)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "test-correlation-id")
	err = h.HandleEvent(ctx, []byte("test message"))
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	time.Sleep(50 * time.Millisecond)

	ctxUser := context.WithValue(context.Background(), rabbitmq.ContextKeyUser, "test-user-id")
	h.Register("test-user-id", conn)
	err = h.HandleEvent(ctxUser, []byte("test message user"))
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	ctxEmpty := context.Background()
	err = h.HandleEvent(ctxEmpty, []byte("test message empty"))
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	ctxUnregistered := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "unregistered-id")
	err = h.HandleEvent(ctxUnregistered, []byte("test message unregistered"))
	if err != nil {
		t.Errorf("expected no error, got %v", err)
	}

	mockCons := &mockConsumer{}
	h.StartConsumer(mockCons)
	if mockCons.topic != "evt.#" {
		t.Errorf("expected topic evt.#, got %v", mockCons.topic)
	}
}

func TestHub_HandleEvent_HeaderKeyFallbacks(t *testing.T) {
	h := NewHub()

	var upgrader = websocket.Upgrader{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			_, _, err := c.ReadMessage()
			if err != nil {
				break
			}
		}
	}))
	defer s.Close()

	url := "ws" + strings.TrimPrefix(s.URL, "http")
	conn, _, err := websocket.DefaultDialer.Dial(url, nil)
	if err != nil {
		t.Fatalf("dial err: %v", err)
	}
	defer func() { _ = conn.Close() }()

	h.Register("header-correlation-id", conn)
	ctx := context.WithValue(context.Background(), rabbitmq.Key(rabbitmq.HeaderCorrelationID), "header-correlation-id")
	if err := h.HandleEvent(ctx, []byte("header correlation payload")); err != nil {
		t.Fatalf("expected no error with header correlation key, got %v", err)
	}

	h.Register("header-user-id", conn)
	ctx = context.WithValue(context.Background(), rabbitmq.Key(rabbitmq.HeaderUser), "header-user-id")
	if err := h.HandleEvent(ctx, []byte("header user payload")); err != nil {
		t.Fatalf("expected no error with header user key, got %v", err)
	}
}

func TestHub_StartConsumer_SubscribeError(t *testing.T) {
	h := NewHub()
	consumer := &mockConsumer{subscribeErr: fmt.Errorf("subscribe failed")}

	called := false
	originalFatalf := fatalf
	fatalf = func(format string, args ...any) {
		called = true
	}
	defer func() {
		fatalf = originalFatalf
	}()

	h.StartConsumer(consumer)

	if !called {
		t.Fatal("expected fatalf to be called on subscribe error")
	}
	if consumer.topic != "evt.#" {
		t.Fatalf("expected topic evt.#, got %q", consumer.topic)
	}
}

// echoServer accepts websocket connections and discards what they send.
func echoServer(t *testing.T) func() *websocket.Conn {
	t.Helper()
	up := websocket.Upgrader{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := up.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}))
	t.Cleanup(s.Close)
	return func() *websocket.Conn {
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http"), nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return c
	}
}

func TestHub_DeliversToAllTabsAndKeepsCorrelationRouting(t *testing.T) {
	// Server side of each connection forwards what the hub wrote to a channel.
	got := make(chan string, 16)
	up := websocket.Upgrader{}
	conns := make(chan *websocket.Conn, 4)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := up.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		conns <- c
	}))
	defer s.Close()
	dial := func() (hubSide, clientSide *websocket.Conn) {
		c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http"), nil)
		if err != nil {
			t.Fatalf("dial: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		srv := <-conns
		t.Cleanup(func() { _ = srv.Close() })
		return srv, c
	}
	read := func(tag string, c *websocket.Conn) {
		go func() {
			for {
				_, m, err := c.ReadMessage()
				if err != nil {
					return
				}
				got <- tag + ":" + string(m)
			}
		}()
	}

	h := NewHub()
	s1, c1 := dial()
	s2, c2 := dial()
	s3, c3 := dial()
	read("a", c1)
	read("b", c2)
	read("c", c3)
	h.Register("sub-1", s1)
	h.Register("sub-1", s2)
	h.Register("sub-2", s3)

	collect := func(n int) map[string]bool {
		out := map[string]bool{}
		for range n {
			select {
			case m := <-got:
				out[m] = true
			case <-time.After(2 * time.Second):
				t.Fatalf("timeout, got %v", out)
			}
		}
		select {
		case m := <-got:
			t.Fatalf("unexpected extra delivery %q", m)
		case <-time.After(100 * time.Millisecond):
		}
		return out
	}

	// User-scoped event: both tabs of sub-1, whichever key carries the user.
	for _, key := range []any{rabbitmq.ContextKeyUserID, rabbitmq.Key(rabbitmq.HeaderUserID), rabbitmq.ContextKeyUser, rabbitmq.Key(rabbitmq.HeaderUser)} {
		ctx := context.WithValue(context.Background(), key, "sub-1")
		if err := h.HandleEvent(ctx, []byte("u")); err != nil {
			t.Fatal(err)
		}
		if m := collect(2); !m["a:u"] || !m["b:u"] {
			t.Errorf("user event via %v: %v", key, m)
		}
	}
	ctx := context.Background()

	// Correlation id equal to a sub still routes (existing behaviour kept).
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "sub-2")
	if err := h.HandleEvent(ctx, []byte("c")); err != nil {
		t.Fatal(err)
	}
	if m := collect(1); !m["c:c"] {
		t.Errorf("correlation event: %v", m)
	}

	// Correlation id and user id naming the same sub: delivered once, not twice.
	ctx = context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "sub-2")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, "sub-2")
	if err := h.HandleEvent(ctx, []byte("d")); err != nil {
		t.Fatal(err)
	}
	if m := collect(1); !m["c:d"] {
		t.Errorf("dedup event: %v", m)
	}

	// Different correlation and user ids: both targets receive it.
	ctx = context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "sub-2")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, "sub-1")
	if err := h.HandleEvent(ctx, []byte("e")); err != nil {
		t.Fatal(err)
	}
	if m := collect(3); !m["a:e"] || !m["b:e"] || !m["c:e"] {
		t.Errorf("both targets: %v", m)
	}

	// Unregister removes only that connection.
	h.Unregister("sub-1", s1)
	ctx = context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "sub-1")
	if err := h.HandleEvent(ctx, []byte("f")); err != nil {
		t.Fatal(err)
	}
	if m := collect(1); !m["b:f"] {
		t.Errorf("after unregister: %v", m)
	}
	h.Unregister("sub-1", s2)
	h.mu.RLock()
	if _, ok := h.clients["sub-1"]; ok {
		t.Error("empty connection set must be removed")
	}
	h.mu.RUnlock()
	h.Unregister("sub-1", s2) // unknown: no-op
	h.Unregister("sub-2", s1) // known id, other conn: no-op
	h.mu.RLock()
	if len(h.clients["sub-2"]) != 1 {
		t.Error("unregistering a foreign conn must not remove sub-2's")
	}
	h.mu.RUnlock()
}

func TestHub_DeadConnectionIsDroppedWithoutFailingTheMessage(t *testing.T) {
	dial := echoServer(t)
	h := NewHub()
	dead, live := dial(), dial()
	h.Register("sub-1", dead)
	h.Register("sub-1", live)
	_ = dead.Close()

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "sub-1")
	if err := h.HandleEvent(ctx, []byte("x")); err != nil {
		t.Fatalf("a dead tab must not nack the event for the others: %v", err)
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	if _, ok := h.clients["sub-1"][dead]; ok {
		t.Error("the dead connection must be dropped")
	}
	if _, ok := h.clients["sub-1"][live]; !ok {
		t.Error("the live connection must stay")
	}
}
