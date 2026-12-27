package http

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

// newRunningHub starts a Hub's Run loop for the duration of the test.
func newRunningHub(t *testing.T) *Hub {
	t.Helper()
	hub := NewHub()
	go hub.Run()
	return hub
}

// syncHub returns once Run has finished every request sent before the call:
// Run handles one request at a time, so an unregister of an unknown client is
// only received after the previous case completed.
func syncHub(hub *Hub) {
	hub.unregister <- &Client{send: make(chan []byte)}
}

func recvMsg(t *testing.T, c *Client) []byte {
	t.Helper()
	select {
	case m, ok := <-c.send:
		if !ok {
			t.Fatal("client send channel closed unexpectedly")
		}
		return m
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for message")
		return nil
	}
}

func TestHub_Run(t *testing.T) {
	hub := newRunningHub(t)
	client := &Client{hub: hub, send: make(chan []byte, 256)}
	hub.register <- client

	// Run handles requests in order, so a broadcast reaching the client proves it
	// was registered. The client set is owned by the Run goroutine and must not
	// be read from the test goroutine.
	msg := []byte("test message")
	hub.broadcast <- msg
	if got := recvMsg(t, client); string(got) != string(msg) {
		t.Errorf("expected message %s, got %s", msg, got)
	}

	// Unregistering closes the client's send channel.
	hub.unregister <- client
	select {
	case _, ok := <-client.send:
		if ok {
			t.Error("expected send channel to be closed after unregister")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timeout waiting for send channel close")
	}

	// The client is gone: a second unregister must not close the channel again.
	hub.unregister <- client
	syncHub(hub)
}

func TestHub_Broadcast(t *testing.T) {
	hub := newRunningHub(t)
	client := &Client{hub: hub, send: make(chan []byte, 256)}
	hub.register <- client
	syncHub(hub) // the client is counted once Run has handled the register

	hub.Broadcast(map[string]string{"foo": "bar"})
	if got := recvMsg(t, client); string(got) != `{"foo":"bar"}` {
		t.Errorf("expected {\"foo\":\"bar\"}, got %s", got)
	}
}

func TestHub_Run_DropsSlowClient(t *testing.T) {
	hub := newRunningHub(t)
	slow := &Client{hub: hub, send: make(chan []byte)} // nobody reads: always full
	fast := &Client{hub: hub, send: make(chan []byte, 4)}
	hub.register <- slow
	hub.register <- fast

	hub.broadcast <- []byte("one")
	if got := recvMsg(t, fast); string(got) != "one" {
		t.Errorf("fast client got %s", got)
	}
	select {
	case _, ok := <-slow.send:
		if ok {
			t.Error("slow client should have been closed, got a message")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("slow client was not closed")
	}

	// The dropped client is no longer served; the hub keeps working.
	hub.broadcast <- []byte("two")
	if got := recvMsg(t, fast); string(got) != "two" {
		t.Errorf("fast client got %s", got)
	}
}

func TestHub_Run_ReplaysBufferToNewClient(t *testing.T) {
	hub := newRunningHub(t)
	hub.addToBuffer([]byte("bufmsg"))
	hub.addToBuffer([]byte("bufmsg2"))

	// Capacity 1: the second buffered message does not fit and is skipped.
	client := &Client{hub: hub, send: make(chan []byte, 1)}
	hub.register <- client
	syncHub(hub)

	if got := recvMsg(t, client); string(got) != "bufmsg" {
		t.Errorf("expected bufmsg, got %s", got)
	}
	select {
	case m := <-client.send:
		t.Errorf("unexpected extra message %s", m)
	default:
	}
}

func TestHub_Broadcast_Error(t *testing.T) {
	hub := NewHub()
	hub.active.Store(1) // pretend a client is connected so the value is encoded
	// An unmarshalable value is logged and dropped, never queued.
	hub.Broadcast(make(chan int))
	if n := len(hub.broadcast); n != 0 {
		t.Errorf("%d messages queued for an unmarshalable value", n)
	}
}

func TestHub_AddToBuffer_Overflow(t *testing.T) {
	hub := NewHub()
	for i := range 60 {
		hub.addToBuffer([]byte{byte(i)})
	}
	if len(hub.buffer) != 50 {
		t.Fatalf("buffer length = %d, want 50", len(hub.buffer))
	}
	if hub.buffer[0][0] != 10 || hub.buffer[49][0] != 59 {
		t.Errorf("buffer should keep the newest 50 messages, got first=%d last=%d", hub.buffer[0][0], hub.buffer[49][0])
	}
}

// stubValidator accepts or rejects tokens.
type stubValidator struct{ err error }

func (s *stubValidator) ValidateToken(context.Context, string) (any, error) {
	if s.err != nil {
		return nil, s.err
	}
	return "valid", nil
}

func wsURL(s *httptest.Server) string { return "ws" + strings.TrimPrefix(s.URL, "http") }

func TestHub_ServeWs_Auth(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetTokenValidator(&stubValidator{})
	s := httptest.NewServer(http.HandlerFunc(hub.ServeWs))
	defer s.Close()

	// Missing token -> 401.
	_, resp, err := websocket.DefaultDialer.Dial(wsURL(s), nil)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing token, got %v (%v)", resp, err)
	}

	// Token the validator rejects -> 401.
	hub.SetTokenValidator(&stubValidator{err: errors.New("bad signature")})
	header := http.Header{"Sec-Websocket-Protocol": {"access_token.bad"}}
	_, resp, err = websocket.DefaultDialer.Dial(wsURL(s), header)
	if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("expected 401 for invalid token, got %v (%v)", resp, err)
	}
}

func TestHub_ServeWs_NotAWebSocketRequest(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetTokenValidator(&stubValidator{})
	w := httptest.NewRecorder()
	req := httptest.NewRequest("GET", "/ws", nil)
	req.Header.Set("Sec-WebSocket-Protocol", "tmf.v1, access_token.good")
	hub.ServeWs(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 from the failed upgrade", w.Code)
	}
}

func TestHub_ServeWs_BroadcastAndPong(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetTokenValidator(&stubValidator{})
	s := httptest.NewServer(http.HandlerFunc(hub.ServeWs))
	defer s.Close()

	header := http.Header{"Sec-Websocket-Protocol": {"tmf.v1, access_token.good"}}
	conn, resp, err := websocket.DefaultDialer.Dial(wsURL(s), header)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "tmf.v1" {
		t.Errorf("negotiated subprotocol = %q, want the fixed tmf.v1 (never the JWT)", got)
	}

	// Dial returns once the upgrade is done, a moment before the hub registers
	// the client. A broadcast with no client is dropped by design, so wait.
	for deadline := time.Now().Add(2 * time.Second); !hub.Active() && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	hub.Broadcast("test-msg")
	_, msg, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read broadcast: %v", err)
	}
	if string(msg) != `"test-msg"` {
		t.Errorf("got %s", msg)
	}

	// A pong extends the server's read deadline; the connection stays open and a
	// normal close is echoed back.
	if err := conn.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatalf("write pong: %v", err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte("ignored")); err != nil {
		t.Fatalf("write text: %v", err)
	}
	if err := conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")); err != nil {
		t.Fatalf("write close: %v", err)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Errorf("expected a normal close echo, got %v", err)
	}
}

func TestHub_ServeWs_UnexpectedCloseIsLogged(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetTokenValidator(&stubValidator{})
	s := httptest.NewServer(http.HandlerFunc(hub.ServeWs))
	defer s.Close()

	conn, _, err := websocket.DefaultDialer.Dial(wsURL(s), http.Header{"Sec-Websocket-Protocol": {"tmf.v1, access_token.good"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	// A close code other than going-away/abnormal is "unexpected" for readPump.
	_ = conn.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseProtocolError, "boom"))
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	_, _, _ = conn.ReadMessage()
	_ = conn.Close()
}

func TestHub_ServeWs_PingsPeer(t *testing.T) {
	hub := NewHub()
	hub.pingPeriod = 10 * time.Millisecond
	hub.SetTokenValidator(&stubValidator{})
	go hub.Run()
	s := httptest.NewServer(http.HandlerFunc(hub.ServeWs))
	defer s.Close()

	conn, _, err := websocket.DefaultDialer.Dial(wsURL(s), http.Header{"Sec-Websocket-Protocol": {"tmf.v1, access_token.good"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	pinged := make(chan struct{}, 1)
	conn.SetPingHandler(func(string) error {
		select {
		case pinged <- struct{}{}:
		default:
		}
		return nil
	})
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()

	select {
	case <-pinged:
	case <-time.After(5 * time.Second):
		t.Fatal("server never pinged the client")
	}
}

// flakyConn fails every Write once its budget is spent.
type flakyConn struct {
	net.Conn
	budget atomic.Int32
}

func (f *flakyConn) Write(b []byte) (int, error) {
	if f.budget.Add(-1) < 0 {
		return 0, errors.New("write failed")
	}
	return f.Conn.Write(b)
}

// dialFlaky connects to a Hub server and returns the client-side connection
// whose writes fail after the budget set by the caller.
func dialFlaky(t *testing.T, hub *Hub) (*websocket.Conn, *flakyConn) {
	t.Helper()
	hub.SetTokenValidator(&stubValidator{})
	s := httptest.NewServer(http.HandlerFunc(hub.ServeWs))
	t.Cleanup(s.Close)

	var fc *flakyConn
	d := websocket.Dialer{NetDial: func(network, addr string) (net.Conn, error) {
		c, err := net.Dial(network, addr)
		if err != nil {
			return nil, err
		}
		fc = &flakyConn{Conn: c}
		fc.budget.Store(1 << 20) // the handshake must succeed
		return fc, nil
	}}
	conn, _, err := d.Dial(wsURL(s), http.Header{"Sec-Websocket-Protocol": {"tmf.v1, access_token.good"}})
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn, fc
}

// runWritePump runs writePump to completion and reports whether it returned.
func runWritePump(c *Client) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		c.writePump()
		close(done)
	}()
	return done
}

func expectReturn(t *testing.T, done <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatalf("writePump did not return after %s", what)
	}
}

func TestClient_WritePump(t *testing.T) {
	t.Run("HubClosedChannelSendsClose", func(t *testing.T) {
		hub := newRunningHub(t)
		conn, _ := dialFlaky(t, hub)
		c := &Client{hub: hub, conn: conn, send: make(chan []byte, 4)}
		close(c.send)
		expectReturn(t, runWritePump(c), "the hub closed the channel")
	})

	t.Run("FirstWriteFails", func(t *testing.T) {
		hub := newRunningHub(t)
		conn, fc := dialFlaky(t, hub)
		fc.budget.Store(0)
		c := &Client{hub: hub, conn: conn, send: make(chan []byte, 4)}
		c.send <- []byte("m1")
		expectReturn(t, runWritePump(c), "a failed write")
	})

	t.Run("QueuedWriteFails", func(t *testing.T) {
		hub := newRunningHub(t)
		conn, fc := dialFlaky(t, hub)
		fc.budget.Store(1) // first frame goes out, the queued ones fail
		c := &Client{hub: hub, conn: conn, send: make(chan []byte, 4)}
		c.send <- []byte("m1")
		c.send <- []byte("m2")
		c.send <- []byte("m3")
		expectReturn(t, runWritePump(c), "a failed queued write")
	})

	t.Run("PingFails", func(t *testing.T) {
		hub := NewHub()
		hub.pingPeriod = 5 * time.Millisecond
		go hub.Run()
		conn, fc := dialFlaky(t, hub)
		fc.budget.Store(0)
		c := &Client{hub: hub, conn: conn, send: make(chan []byte, 4)}
		expectReturn(t, runWritePump(c), "a failed ping")
	})
}

func TestHub_Active_FollowsClientsAndFiresHook(t *testing.T) {
	hub := NewHub()
	hooks := make(chan struct{}, 8)
	hub.SetActivityHook(func() { hooks <- struct{}{} })
	go hub.Run()

	waitHook := func(want bool) {
		t.Helper()
		select {
		case <-hooks:
		case <-time.After(2 * time.Second):
			t.Fatal("activity hook not called")
		}
		if hub.Active() != want {
			t.Fatalf("Active() = %v, want %v", hub.Active(), want)
		}
	}

	if hub.Active() {
		t.Fatal("Active() before any client")
	}
	a := &Client{hub: hub, send: make(chan []byte, 4)}
	b := &Client{hub: hub, send: make(chan []byte, 4)}
	hub.register <- a
	waitHook(true)
	hub.register <- b // every registration fires the hook (retries a failed consumer start)
	waitHook(true)
	hub.unregister <- a
	syncHub(hub)
	if !hub.Active() {
		t.Fatal("Active() false with one client left")
	}
	select {
	case <-hooks:
		t.Fatal("hook called for a non-final departure")
	default:
	}
	hub.unregister <- b
	waitHook(false)
}

func TestHub_Active_DroppedSlowClientCounts(t *testing.T) {
	hub := NewHub()
	hooks := make(chan struct{}, 4)
	hub.SetActivityHook(func() { hooks <- struct{}{} })
	go hub.Run()
	slow := &Client{hub: hub, send: make(chan []byte)}
	hub.register <- slow
	<-hooks
	hub.broadcast <- []byte("x") // slow is full: dropped by Run
	select {
	case <-hooks:
	case <-time.After(2 * time.Second):
		t.Fatal("hook not called when the last client was dropped")
	}
	if hub.Active() {
		t.Error("Active() true after the only client was dropped")
	}
}

// With no client connected Broadcast does nothing: no JSON encoding (an
// unmarshalable value would be logged), nothing queued, nothing counted.
func TestHub_Broadcast_NoClient_DoesNothing(t *testing.T) {
	hub := NewHub()
	hub.Broadcast(make(chan int))
	hub.Broadcast(map[string]string{"a": "b"})
	if n := len(hub.broadcast); n != 0 {
		t.Errorf("%d messages queued with no client", n)
	}
	if hub.Dropped() != 0 {
		t.Errorf("Dropped() = %d with no client", hub.Dropped())
	}
}

// A full broadcast queue (Run not keeping up) must not block the caller: the
// message is dropped and counted.
func TestHub_Broadcast_FullQueue_DropsAndCounts(t *testing.T) {
	hub := NewHub() // Run is not started: nothing drains the queue
	hub.active.Store(1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range broadcastQueueSize {
			hub.Broadcast(map[string]int{"n": 1})
		}
		if hub.Dropped() != 0 {
			t.Errorf("Dropped() = %d before the queue was full", hub.Dropped())
		}
		for range 3 { // drops 1 and 2 are logged (powers of two), 3 is not
			hub.Broadcast(map[string]int{"n": 2})
		}
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Broadcast blocked on a full queue")
	}
	if got := hub.Dropped(); got != 3 {
		t.Errorf("Dropped() = %d, want 3", got)
	}
	if got := len(hub.broadcast); got != broadcastQueueSize {
		t.Errorf("queue length = %d, want %d", got, broadcastQueueSize)
	}
}
