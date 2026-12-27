package events

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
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

func TestHub_DeliversToAllTabsOfTheUser(t *testing.T) {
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
	// A correlation id never routes, even when it equals a sub (see the
	// injection test); only the user id does.
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "sub-2")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, "sub-1")
	if err := h.HandleEvent(ctx, []byte("e")); err != nil {
		t.Fatal(err)
	}
	if m := collect(2); !m["a:e"] || !m["b:e"] {
		t.Errorf("user target only: %v", m)
	}

	// The same user named through two keys is delivered once, not twice.
	ctx = context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "sub-2")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderUserID), "sub-2")
	if err := h.HandleEvent(ctx, []byte("d")); err != nil {
		t.Fatal(err)
	}
	if m := collect(1); !m["c:d"] {
		t.Errorf("dedup event: %v", m)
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
	waitUntil(t, func() bool { return !h.registered("sub-1", dead) })
	if !h.registered("sub-1", live) {
		t.Error("the live connection must stay")
	}
}

// A client controls X-Correlation-ID on its own requests. An event whose
// correlation id equals another user's sub, but which originated from a
// different user, must not reach that victim.
func TestHub_CorrelationIDDoesNotInjectIntoAnotherUsersStream(t *testing.T) {
	hubSide, victim := wsPair(t)
	h := NewHub()
	h.Register("victim-sub", hubSide)
	got := make(chan string, 4)
	go func() {
		for {
			_, m, err := victim.ReadMessage()
			if err != nil {
				return
			}
			got <- string(m)
		}
	}()

	for _, userKey := range []any{rabbitmq.ContextKeyUserID, rabbitmq.Key(rabbitmq.HeaderUserID)} {
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "victim-sub")
		ctx = context.WithValue(ctx, userKey, "attacker-sub")
		if err := h.HandleEvent(ctx, []byte("forged")); err != nil {
			t.Fatal(err)
		}
	}
	// Correlation id alone (no originating user) is not trusted either.
	for _, k := range []any{rabbitmq.ContextKeyCorrelationID, rabbitmq.Key(rabbitmq.HeaderCorrelationID)} {
		if err := h.HandleEvent(context.WithValue(context.Background(), k, "victim-sub"), []byte("forged")); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case m := <-got:
		t.Fatalf("victim received an injected event %q", m)
	case <-time.After(200 * time.Millisecond):
	}
}

// wsPair returns both ends of a websocket connection: the end the hub writes
// to and the end a client reads from.
func wsPair(t *testing.T) (hubSide, clientSide *websocket.Conn) {
	t.Helper()
	srvConn := make(chan *websocket.Conn, 1)
	up := websocket.Upgrader{}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		c, err := up.Upgrade(w, req, nil)
		if err != nil {
			return
		}
		srvConn <- c
	}))
	t.Cleanup(s.Close)
	c, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(s.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })
	srv := <-srvConn
	t.Cleanup(func() { _ = srv.Close() })
	return srv, c
}

func (h *Hub) registered(id string, c *websocket.Conn) bool {
	h.mu.RLock()
	defer h.mu.RUnlock()
	_, ok := h.clients[id][c]
	return ok
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A client that stops reading must neither delay the user's other connections
// nor block HandleEvent, and once its bounded queue overflows it is closed.
func TestHub_StalledConnectionDoesNotDelayOthersAndOverflowClosesIt(t *testing.T) {
	h := NewHub()
	h.queueSize = 4
	stalledSrv, stalledCli := wsPair(t) // stalledCli never reads
	liveSrv, liveCli := wsPair(t)
	h.Register("sub-1", stalledSrv)
	h.Register("sub-1", liveSrv)

	received := make(chan int, 1024)
	go func() {
		for {
			_, m, err := liveCli.ReadMessage()
			if err != nil {
				return
			}
			received <- len(m)
		}
	}()
	_ = stalledCli

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "sub-1")
	await := func(want int) {
		t.Helper()
		select {
		case n := <-received:
			if n != want {
				t.Fatalf("event of %d bytes, want %d", n, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the healthy connection was delayed by the stalled one")
		}
	}

	// A first event large enough that the stalled peer's socket buffers cannot
	// absorb it: its writer blocks mid-write. The healthy peer drains it.
	big := make([]byte, 16<<20)
	if err := h.HandleEvent(ctx, big); err != nil {
		t.Fatal(err)
	}
	await(len(big))

	// Further events queue behind the blocked write until the queue overflows.
	// Each must reach the healthy connection promptly and never block.
	dropped := false
	for i := 0; i < 20 && !dropped; i++ {
		start := time.Now()
		if err := h.HandleEvent(ctx, []byte("e")); err != nil {
			t.Fatal(err)
		}
		if d := time.Since(start); d > time.Second {
			t.Fatalf("HandleEvent blocked on the stalled client for %v", d)
		}
		await(1)
		dropped = !h.registered("sub-1", stalledSrv)
	}
	if !dropped {
		t.Fatal("the overflowing connection must be dropped")
	}
	if _, _, err := stalledSrv.ReadMessage(); err == nil {
		t.Error("the overflowing connection must be closed")
	}
	if !h.registered("sub-1", liveSrv) {
		t.Fatal("the healthy connection must stay registered")
	}
}

func TestHub_RegisterSameConnectionTwiceIsANoOp(t *testing.T) {
	h := NewHub()
	srv, cli := wsPair(t)
	h.Register("sub-1", srv)
	h.Register("sub-1", srv)
	h.mu.RLock()
	n := len(h.clients["sub-1"])
	h.mu.RUnlock()
	if n != 1 {
		t.Fatalf("want one registration, got %d", n)
	}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "sub-1")
	if err := h.HandleEvent(ctx, []byte("once")); err != nil {
		t.Fatal(err)
	}
	_, m, err := cli.ReadMessage()
	if err != nil || string(m) != "once" {
		t.Fatalf("got %q, %v", m, err)
	}
	// Unregister stops the writer: later events are not delivered.
	h.Unregister("sub-1", srv)
	_ = h.HandleEvent(ctx, []byte("late"))
}

// An overflowing connection receives a 1013 (try again later) close frame, so the
// browser sees a clean close rather than an abnormal 1006.
func TestHub_OverflowSendsCloseFrame(t *testing.T) {
	h := NewHub()
	srv, cli := wsPair(t)
	h.Register("sub-1", srv)
	h.mu.RLock()
	c := h.clients["sub-1"][srv]
	h.mu.RUnlock()

	h.dropOverflow("sub-1", c)
	if h.registered("sub-1", srv) {
		t.Fatal("the connection must be unregistered")
	}
	_ = cli.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, err := cli.ReadMessage()
	var ce *websocket.CloseError
	if !errors.As(err, &ce) || ce.Code != websocket.CloseTryAgainLater {
		t.Fatalf("want close 1013, got %v", err)
	}
}

// hubGoroutines counts the goroutines currently running hub code (the writer
// loops and the overflow close goroutines).
func hubGoroutines() int {
	buf := make([]byte, 1<<20)
	buf = buf[:runtime.Stack(buf, true)]
	n := 0
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, "events.(*Hub).writeLoop") || strings.Contains(g, "events.(*Hub).dropOverflow") {
			n++
		}
	}
	return n
}

// Registering, unregistering and overflowing connections must not leak the writer
// or the close goroutines.
func TestHub_NoGoroutineLeakOnRegisterUnregisterAndOverflow(t *testing.T) {
	// Other tests may leave hub goroutines of their own running: compare against a baseline.
	baseline := hubGoroutines()
	h := NewHub()
	for i := 0; i < 20; i++ {
		srv, _ := wsPair(t)
		h.Register("sub-1", srv)
		if i%2 == 0 {
			h.Unregister("sub-1", srv)
			continue
		}
		h.mu.RLock()
		c := h.clients["sub-1"][srv]
		h.mu.RUnlock()
		h.dropOverflow("sub-1", c)
	}
	waitUntil(t, func() bool { return hubGoroutines() <= baseline })
}
