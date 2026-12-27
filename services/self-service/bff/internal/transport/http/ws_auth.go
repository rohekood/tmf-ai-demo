package http

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tmf/services/self-service/bff/internal/auth"

	"github.com/gorilla/websocket"
)

// wsTokenPrefix marks the Sec-WebSocket-Protocol entry that carries the JWT:
// "access_token.<JWT>". The browser WebSocket API cannot set an Authorization
// header, and a query parameter would put the token in proxy and access logs,
// so the subprotocol header is the only accepted transport.
const wsTokenPrefix = "access_token."

// wsProtocol is the fixed subprotocol the server selects. Browsers require the
// server to pick one of the offered subprotocols, so clients offer
// [wsProtocol, "access_token.<JWT>"] and the 101 response only carries
// wsProtocol: the JWT is never echoed back through proxies.
const wsProtocol = "tmf.v1"

// eventsPingPeriod is how often /ws/events pings the peer; the peer must answer
// (or send anything) within eventsReadTimeout. Tests shorten the ping period.
var eventsPingPeriod = 54 * time.Second

const eventsReadTimeout = 60 * time.Second

var (
	errWSNoToken      = errors.New("missing token")
	errWSInvalidToken = errors.New("invalid token")
)

// NewWSUpgrader returns an upgrader whose CheckOrigin enforces the origin
// policy: requests without an Origin header (non-browser clients, which are not
// a cross-site hijacking vector and still need a token) pass; otherwise the
// Origin must equal the request Host (same origin) or exactly match one of
// allowedOrigins (for example "http://localhost:5173"). An empty list means
// same-origin only.
//
// The same-origin comparison is on the host (with port) only: the scheme is not
// compared and default ports are not normalised. That is safe because browsers
// set Origin and Host themselves and every request still needs a valid token;
// a non-browser client can send any Host but is not a hijacking vector. If the
// BFF is ever served over TLS directly, add a scheme check. A reverse proxy in
// front (the ui-020 nginx /ws location) must pass Host (nginx.conf sets it
// from $http_host, which keeps the port; $host would drop it), Origin and
// Sec-WebSocket-Protocol through unchanged, or same-origin requests are
// rejected.
//
// The upgrader selects wsProtocol and does not enable permessage-deflate:
// events are small JSON frames, where compression saves little and costs CPU
// and per-connection memory.
func NewWSUpgrader(allowedOrigins []string) *websocket.Upgrader {
	allowed := make(map[string]bool, len(allowedOrigins))
	for _, o := range allowedOrigins {
		if o = strings.TrimSpace(o); o != "" {
			allowed[o] = true
		}
	}
	return &websocket.Upgrader{
		ReadBufferSize:  1024,
		WriteBufferSize: 1024,
		Subprotocols:    []string{wsProtocol},
		CheckOrigin: func(r *http.Request) bool {
			origin := r.Header.Get("Origin")
			if origin == "" {
				return true
			}
			if allowed[origin] {
				return true
			}
			u, err := url.Parse(origin)
			return err == nil && u.Host != "" && strings.EqualFold(u.Host, r.Host)
		},
	}
}

// authenticateWS extracts the JWT from the Sec-WebSocket-Protocol header and
// validates it. It returns the validated claims. It fails closed when no
// validator is configured. Errors never contain the token.
func authenticateWS(r *http.Request, v auth.TokenValidator) (claims any, err error) {
	var token string
	for _, p := range websocket.Subprotocols(r) {
		if after, ok := strings.CutPrefix(p, wsTokenPrefix); ok {
			token = after
			break
		}
	}
	if token == "" {
		return nil, errWSNoToken
	}
	if v == nil {
		return nil, errWSInvalidToken
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	claims, err = v.ValidateToken(ctx, token)
	if err != nil {
		slog.Warn("WebSocket token rejected", "error", err)
		return nil, errWSInvalidToken
	}
	return claims, nil
}

// closeAtExpiry closes conn with a policy-violation close frame when the token
// expires, so a socket never outlives its token (the client reconnects with a
// fresh one). It returns a stop func; claims without exp never expire. Safe to
// use next to a concurrent writer: WriteControl and Close may run concurrently
// with other methods.
func closeAtExpiry(conn *websocket.Conn, claims any) (stop func() bool) {
	exp := auth.ExpiryFromClaims(claims)
	if exp.IsZero() {
		return func() bool { return false }
	}
	t := time.AfterFunc(time.Until(exp), func() {
		slog.Info("WebSocket closed: token expired")
		_ = conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "token expired"),
			time.Now().Add(time.Second))
		_ = conn.Close()
	})
	return t.Stop
}

// EventsOption configures NewEventsHandler.
type EventsOption func(*eventsOptions)

type eventsOptions struct{ limiter *RateLimiter }

// WithRateLimiter limits the handler's connects per user and the data frames
// each connection may send. A nil limiter limits nothing.
func WithRateLimiter(rl *RateLimiter) EventsOption {
	return func(o *eventsOptions) { o.limiter = rl }
}

// ClientRegistry receives authenticated /ws/events connections.
type ClientRegistry interface {
	Register(clientID string, conn *websocket.Conn)
	Unregister(clientID string, conn *websocket.Conn)
}

// NewEventsHandler serves /ws/events: it checks the origin, validates the JWT
// from the Sec-WebSocket-Protocol header (fail closed when no validator is
// configured), and registers the connection under the token's sub claim (a
// user may have several connections, one per tab). Any client-supplied id
// (query parameter) is ignored. The handler then runs the connection's read
// loop (close frames, pings and pongs), unregisters it when the peer goes away
// and closes it when the token expires.
func NewEventsHandler(v auth.TokenValidator, up *websocket.Upgrader, reg ClientRegistry, opts ...EventsOption) http.Handler {
	var o eventsOptions
	for _, opt := range opts {
		opt(&o)
	}
	pingPeriod := eventsPingPeriod
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.CheckOrigin(r) {
			slog.Warn("WebSocket /ws/events rejected: origin not allowed", "origin", r.Header.Get("Origin"))
			http.Error(w, "Forbidden: origin not allowed", http.StatusForbidden)
			return
		}
		claims, err := authenticateWS(r, v)
		if err == nil && auth.SubjectFromClaims(claims) == "" {
			err = errWSInvalidToken
		}
		if err != nil {
			http.Error(w, "Unauthorized: "+err.Error(), http.StatusUnauthorized)
			return
		}
		id := auth.SubjectFromClaims(claims)
		if !o.limiter.allowUserConnect(w, r, id) {
			return
		}
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			slog.Error("WebSocket upgrade error", "error", err)
			return
		}
		reg.Register(id, conn)
		stopExpiry := closeAtExpiry(conn, claims)
		defer func() {
			stopExpiry()
			reg.Unregister(id, conn)
			_ = conn.Close()
		}()
		serveEventsConn(conn, pingPeriod, o.limiter)
	})
}

// serveEventsConn runs the read loop of a /ws/events connection until the peer
// closes it, errors, goes silent past the read timeout, or the conn is closed.
// gorilla answers pings and echoes close frames while reading; the server also
// pings so a dead peer is detected.
func serveEventsConn(conn *websocket.Conn, pingPeriod time.Duration, rl *RateLimiter) {
	extend := func() { _ = conn.SetReadDeadline(time.Now().Add(eventsReadTimeout)) }
	conn.SetReadLimit(512)
	extend()
	conn.SetPongHandler(func(string) error { extend(); return nil })
	conn.SetPingHandler(func(data string) error {
		extend()
		return conn.WriteControl(websocket.PongMessage, []byte(data), time.Now().Add(time.Second))
	})

	done := make(chan struct{})
	defer close(done)
	go func() {
		ticker := time.NewTicker(pingPeriod)
		defer ticker.Stop()
		for {
			select {
			case <-ticker.C:
				// A failed ping needs no handling: the read loop errors on a dead conn.
				_ = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(time.Second))
			case <-done:
				return
			}
		}
	}()

	// Pings, pongs and close frames are handled inside ReadMessage; only data
	// frames, which this endpoint has no use for, count against the limit.
	msgLimit := rl.messageLimiter()
	for {
		if _, _, err := conn.ReadMessage(); err != nil || rl.closeIfOverMessageLimit(conn, msgLimit) {
			return
		}
	}
}
