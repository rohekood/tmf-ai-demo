package http

import (
	"bytes"
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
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
	}
	return &validator.ValidatedClaims{RegisteredClaims: validator.RegisteredClaims{Subject: tok}}, nil
}

type fakeRegistry struct {
	mu    sync.Mutex
	conns map[string]*websocket.Conn
	ch    chan string
}

func newFakeRegistry() *fakeRegistry {
	return &fakeRegistry{conns: map[string]*websocket.Conn{}, ch: make(chan string, 4)}
}

func (f *fakeRegistry) Register(id string, c *websocket.Conn) {
	f.mu.Lock()
	f.conns[id] = c
	f.mu.Unlock()
	f.ch <- id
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
	c, resp, err := dialWith(t, s, "?id=mallory", "https://app.example.com", "access_token.alice")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = c.Close() }()
	if got := resp.Header.Get("Sec-WebSocket-Protocol"); got != "access_token.alice" {
		t.Errorf("subprotocol = %q", got)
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
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)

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
	if strings.Contains(buf.String(), "secret-jwt") {
		t.Errorf("the token must never be logged: %s", buf.String())
	}
}
