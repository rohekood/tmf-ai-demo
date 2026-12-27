package http

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/auth0/go-jwt-middleware/v2/validator"
	"github.com/gorilla/websocket"
)

// claimsValidator accepts every token and reports sub = the token itself, except
// "bad" (rejected) and "nosub" (valid but without a subject).
type claimsValidator struct{}

func (claimsValidator) ValidateToken(_ context.Context, tok string) (any, error) {
	switch tok {
	case "bad", "expired":
		return nil, errors.New("token is expired or invalid")
	case "nosub":
		return &validator.ValidatedClaims{}, nil
	case "short": // expires in 1-1.5s (exp has second resolution)
		return &validator.ValidatedClaims{RegisteredClaims: validator.RegisteredClaims{Subject: tok, Expiry: time.Now().Add(1500 * time.Millisecond).Unix()}}, nil
	case "lapsed": // already past exp (inside the validator's clock skew)
		return &validator.ValidatedClaims{RegisteredClaims: validator.RegisteredClaims{Subject: tok, Expiry: time.Now().Add(-10 * time.Second).Unix()}}, nil
	}
	return &validator.ValidatedClaims{RegisteredClaims: validator.RegisteredClaims{Subject: tok}}, nil
}

type fakeRegistry struct {
	mu    sync.Mutex
	conns map[string][]*websocket.Conn
	ch    chan string
	gone  chan string
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{conns: map[string][]*websocket.Conn{}, ch: make(chan string, 8), gone: make(chan string, 8)}
}

func (f *fakeRegistry) Register(id string, c *websocket.Conn) {
	f.mu.Lock()
	f.conns[id] = append(f.conns[id], c)
	f.mu.Unlock()
	f.ch <- id
}

func (f *fakeRegistry) Unregister(id string, c *websocket.Conn) {
	f.mu.Lock()
	kept := f.conns[id][:0]
	for _, x := range f.conns[id] {
		if x != c {
			kept = append(kept, x)
		}
	}
	f.conns[id] = kept
	f.mu.Unlock()
	f.gone <- id
}

func (f *fakeRegistry) count(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns[id])
}

func waitCh(t *testing.T, ch <-chan string, what string) string {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(3 * time.Second):
		t.Fatalf("timeout waiting for %s", what)
		return ""
	}
}

func dialWith(t *testing.T, s *httptest.Server, path, origin string, protocols ...string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	d := websocket.Dialer{Subprotocols: protocols}
	h := http.Header{}
	if origin != "" {
		h.Set("Origin", origin)
	}
	return d.Dial(wsURL(s)+path, h)
}

func TestEventsHandler_Auth(t *testing.T) {
	reg := newFakeRegistry()
	allowed := []string{"https://app.example.com"}
	s := httptest.NewServer(NewEventsHandler(claimsValidator{}, NewWSUpgrader(allowed), reg))
	defer s.Close()

	reject := func(name string, want int, origin string, protocols ...string) {
		t.Helper()
		_, resp, err := dialWith(t, s, "", origin, protocols...)
		if err == nil || resp == nil || resp.StatusCode != want {
			t.Errorf("%s: want status %d, got %v (%v)", name, want, resp, err)
		}
	}
	reject("no token", http.StatusUnauthorized, "https://app.example.com")
	reject("other subprotocol only", http.StatusUnauthorized, "https://app.example.com", "graphql-ws")
	reject("invalid token", http.StatusUnauthorized, "https://app.example.com", "access_token.bad")
	reject("expired token", http.StatusUnauthorized, "https://app.example.com", "access_token.expired")
	reject("token without subject", http.StatusUnauthorized, "https://app.example.com", "access_token.nosub")
	reject("disallowed origin", http.StatusForbidden, "https://evil.example.com", "access_token.alice")
	reject("disallowed origin without token", http.StatusForbidden, "https://evil.example.com")
	select {
	case id := <-reg.ch:
		t.Fatalf("rejected connection was registered as %q", id)
	default:
	}

	// A token in the query string is never accepted.
	_, resp, err := dialWith(t, s, "?access_token=alice", "https://app.example.com")
	if err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Errorf("query token must not authenticate, got %v (%v)", resp, err)
	}

	// Valid token + allowed origin: connects, echoes the subprotocol, and the
	// client id is the token subject, not the id query parameter.
	c, resp, err := dialWith(t, s, "?id=mallory", "https://app.example.com", "tmf.v1", "access_token.alice")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "tmf.v1" {
		t.Errorf("subprotocol = %q, want the fixed tmf.v1", got)
	}
	select {
	case id := <-reg.ch:
		if id != "alice" {
			t.Errorf("client id = %q, want alice (the token sub), query id must be ignored", id)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("client was not registered")
	}
}

func TestEventsHandler_NoValidatorFailsClosed(t *testing.T) {
	s := httptest.NewServer(NewEventsHandler(nil, NewWSUpgrader(nil), newFakeRegistry()))
	defer s.Close()
	_, resp, err := dialWith(t, s, "", "", "access_token.alice")
	if err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("want 401 without a validator, got %v (%v)", resp, err)
	}
}

func TestEventsHandler_NotAWebSocketRequest(t *testing.T) {
	h := NewEventsHandler(claimsValidator{}, NewWSUpgrader(nil), newFakeRegistry())
	req := httptest.NewRequest(http.MethodGet, "/ws/events", nil)
	req.Header.Set("Sec-WebSocket-Protocol", "access_token.alice")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Errorf("status = %d, want 400 from the failed upgrade", w.Code)
	}
}

func TestOriginPolicy(t *testing.T) {
	req := func(host, origin string) *http.Request {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/ws", nil)
		if origin != "" {
			r.Header.Set("Origin", origin)
		}
		return r
	}
	cases := []struct {
		name    string
		allowed []string
		host    string
		origin  string
		want    bool
	}{
		{"no origin header (non-browser client)", nil, "bff:8080", "", true},
		{"empty list: same origin", nil, "app.example.com", "https://app.example.com", true},
		{"empty list: cross origin", nil, "bff:8080", "http://localhost:5173", false},
		{"allowlisted exact", []string{"http://localhost:5173"}, "bff:8080", "http://localhost:5173", true},
		{"allowlist is exact, not prefix", []string{"http://localhost"}, "bff:8080", "http://localhost.evil.com", false},
		{"allowlist is exact, port matters", []string{"http://localhost"}, "bff:8080", "http://localhost:5173", false},
		{"unparsable origin", []string{"x"}, "bff:8080", "://bad", false},
		{"null origin", nil, "bff:8080", "null", false},
		{"blank entries ignored", []string{"", " "}, "bff:8080", "", true},
	}
	for _, c := range cases {
		up := NewWSUpgrader(c.allowed)
		if got := up.CheckOrigin(req(c.host, c.origin)); got != c.want {
			t.Errorf("%s: CheckOrigin = %v, want %v", c.name, got, c.want)
		}
	}
}

func TestServeWs_DebugOriginAndNoTokenLogging(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(prev)

	hub := newRunningHub(t)
	hub.SetTokenValidator(claimsValidator{})
	hub.SetAllowedOrigins([]string{"https://app.example.com"})
	s := httptest.NewServer(http.HandlerFunc(hub.ServeWs))
	defer s.Close()

	_, resp, err := dialWith(t, s, "", "https://evil.example.com", "access_token.secret-jwt")
	if err == nil || resp.StatusCode != http.StatusForbidden {
		t.Fatalf("disallowed origin must be 403, got %v (%v)", resp, err)
	}
	_, resp, err = dialWith(t, s, "", "https://app.example.com", "access_token.bad")
	if err == nil || resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bad token must be 401, got %v (%v)", resp, err)
	}
	c, _, err := dialWith(t, s, "", "https://app.example.com", "access_token.secret-jwt")
	if err != nil {
		t.Fatalf("allowed origin + token must connect: %v", err)
	}
	_ = c.Close()
	out := buf.String()
	if strings.Contains(out, "secret-jwt") {
		t.Errorf("the token must never be logged: %s", out)
	}
	for _, want := range []string{
		`"level":"WARN"`,
		`"msg":"WebSocket /ws/debug rejected: origin not allowed"`,
		`"origin":"https://evil.example.com"`,
		`"msg":"WebSocket connection rejected"`,
		`"error":`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %s: %s", want, out)
		}
	}
}

func TestSubprotocol_JWTIsNeverEchoed(t *testing.T) {
	s := httptest.NewServer(NewEventsHandler(claimsValidator{}, NewWSUpgrader(nil), newFakeRegistry()))
	defer s.Close()

	// Offered in either order, the fixed protocol is selected.
	for _, offer := range [][]string{{"tmf.v1", "access_token.alice"}, {"access_token.alice", "tmf.v1"}} {
		c, resp, err := dialWith(t, s, "", "", offer...)
		if err != nil {
			t.Fatalf("dial %v: %v", offer, err)
		}
		if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "tmf.v1" {
			t.Errorf("offer %v: selected %q, want tmf.v1", offer, got)
		}
		if c.Subprotocol() != "tmf.v1" {
			t.Errorf("offer %v: client sees %q", offer, c.Subprotocol())
		}
		_ = c.Close()
	}

	// A client that offers only the token gets no subprotocol and no echo.
	c, resp, err := dialWith(t, s, "", "", "access_token.alice")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "" {
		t.Errorf("token-only offer: header %q, the JWT must not be echoed", got)
	}
}

func TestEventsHandler_SameSubTwoTabs(t *testing.T) {
	reg := newFakeRegistry()
	s := httptest.NewServer(NewEventsHandler(claimsValidator{}, NewWSUpgrader(nil), reg))
	defer s.Close()

	c1, _, err := dialWith(t, s, "", "", "tmf.v1", "access_token.alice")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c1.Close() }()
	c2, _, err := dialWith(t, s, "", "", "tmf.v1", "access_token.alice")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c2.Close() }()
	waitCh(t, reg.ch, "first register")
	waitCh(t, reg.ch, "second register")
	if n := reg.count("alice"); n != 2 {
		t.Fatalf("want both tabs registered, got %d", n)
	}

	// Closing one tab unregisters only that connection; the other stays open.
	_ = c1.WriteMessage(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""))
	_ = c1.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := c1.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		t.Errorf("close frame must be echoed, got %v", err)
	}
	if id := waitCh(t, reg.gone, "unregister"); id != "alice" {
		t.Errorf("unregistered %q", id)
	}
	if n := reg.count("alice"); n != 1 {
		t.Errorf("want 1 connection left, got %d", n)
	}
}

func TestEventsHandler_DroppedConnectionIsUnregistered(t *testing.T) {
	reg := newFakeRegistry()
	s := httptest.NewServer(NewEventsHandler(claimsValidator{}, NewWSUpgrader(nil), reg))
	defer s.Close()
	c, _, err := dialWith(t, s, "", "", "tmf.v1", "access_token.bob")
	if err != nil {
		t.Fatal(err)
	}
	waitCh(t, reg.ch, "register")
	_ = c.UnderlyingConn().Close() // no close frame: abrupt disconnect
	if id := waitCh(t, reg.gone, "unregister"); id != "bob" {
		t.Errorf("unregistered %q", id)
	}
}

func TestEventsHandler_PingPong(t *testing.T) {
	old := eventsPingPeriod
	eventsPingPeriod = 10 * time.Millisecond
	reg := newFakeRegistry()
	h := NewEventsHandler(claimsValidator{}, NewWSUpgrader(nil), reg) // reads the period now
	eventsPingPeriod = old
	s := httptest.NewServer(h)
	defer s.Close()
	c, _, err := dialWith(t, s, "", "", "tmf.v1", "access_token.carol")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()

	// The server pings on its own ...
	pinged := make(chan struct{}, 1)
	c.SetPingHandler(func(string) error {
		select {
		case pinged <- struct{}{}:
		default:
		}
		return nil
	})
	// ... and answers a client ping with a pong carrying the payload.
	pong := make(chan string, 1)
	c.SetPongHandler(func(p string) error { pong <- p; return nil })
	go func() {
		for {
			if _, _, err := c.ReadMessage(); err != nil {
				return
			}
		}
	}()
	waitSig := func(ch <-chan struct{}, what string) {
		select {
		case <-ch:
		case <-time.After(3 * time.Second):
			t.Fatalf("timeout waiting for %s", what)
		}
	}
	waitSig(pinged, "server ping")
	// A pong (the answer to the server ping) is accepted and extends the deadline.
	if err := c.WriteControl(websocket.PongMessage, nil, time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteControl(websocket.PingMessage, []byte("hi"), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case p := <-pong:
		if p != "hi" {
			t.Errorf("pong payload %q", p)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no pong for the client ping")
	}
}

func TestEventsHandler_ClosesAtTokenExpiry(t *testing.T) {
	reg := newFakeRegistry()
	s := httptest.NewServer(NewEventsHandler(claimsValidator{}, NewWSUpgrader(nil), reg))
	defer s.Close()

	for _, tok := range []string{"short", "lapsed"} {
		c, _, err := dialWith(t, s, "", "", "tmf.v1", "access_token."+tok)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		start := time.Now()
		_, _, err = c.ReadMessage()
		if !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
			t.Errorf("%s: want a policy-violation close at token expiry, got %v", tok, err)
		}
		if tok == "short" && time.Since(start) < 200*time.Millisecond {
			t.Errorf("closed after %v, before the token expired", time.Since(start))
		}
		_ = c.Close()
		waitCh(t, reg.ch, "register")
		waitCh(t, reg.gone, "unregister")
	}
}

func TestServeWs_FailsClosedWithoutValidator(t *testing.T) {
	hub := newRunningHub(t) // no validator
	s := httptest.NewServer(http.HandlerFunc(hub.ServeWs))
	defer s.Close()
	for _, protos := range [][]string{nil, {"tmf.v1", "access_token.anything"}} {
		_, resp, err := dialWith(t, s, "", "", protos...)
		if err == nil || resp == nil || resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("protocols %v: want 401 without a validator, got %v (%v)", protos, resp, err)
		}
	}
}

func TestServeWs_ClosesAtTokenExpiry(t *testing.T) {
	hub := newRunningHub(t)
	hub.SetTokenValidator(claimsValidator{})
	s := httptest.NewServer(http.HandlerFunc(hub.ServeWs))
	defer s.Close()
	c, resp, err := dialWith(t, s, "", "", "tmf.v1", "access_token.short")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = c.Close() }()
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "tmf.v1" {
		t.Errorf("selected %q, want tmf.v1", got)
	}
	_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
	if _, _, err := c.ReadMessage(); !websocket.IsCloseError(err, websocket.ClosePolicyViolation) {
		t.Errorf("want a policy-violation close at token expiry, got %v", err)
	}
}
