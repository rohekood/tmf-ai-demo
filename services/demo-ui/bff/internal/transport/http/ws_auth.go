package http

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tmf/services/demo-ui/bff/internal/auth"

	"github.com/gorilla/websocket"
)

// wsTokenPrefix marks the Sec-WebSocket-Protocol entry that carries the JWT:
// "access_token.<JWT>". The browser WebSocket API cannot set an Authorization
// header, and a query parameter would put the token in proxy and access logs,
// so the subprotocol header is the only accepted transport.
const wsTokenPrefix = "access_token."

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
// validates it. It returns the validated claims and the exact subprotocol the
// upgrade must echo back. Errors never contain the token.
func authenticateWS(r *http.Request, v auth.TokenValidator) (claims any, protocol string, err error) {
	var token string
	for _, p := range websocket.Subprotocols(r) {
		if after, ok := strings.CutPrefix(p, wsTokenPrefix); ok {
			token, protocol = after, p
			break
		}
	}
	if token == "" {
		return nil, "", errWSNoToken
	}
	if v == nil {
		return nil, "", errWSInvalidToken
	}
	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	claims, err = v.ValidateToken(ctx, token)
	if err != nil {
		log.Printf("WebSocket token rejected: %v", err)
		return nil, "", errWSInvalidToken
	}
	return claims, protocol, nil
}

// ClientRegistry receives authenticated /ws/events connections.
type ClientRegistry interface {
	Register(clientID string, conn *websocket.Conn)
}

// NewEventsHandler serves /ws/events: it checks the origin, validates the JWT
// from the Sec-WebSocket-Protocol header (fail closed when no validator is
// configured), and registers the connection under the token's sub claim. Any
// client-supplied id (query parameter) is ignored.
func NewEventsHandler(v auth.TokenValidator, up *websocket.Upgrader, reg ClientRegistry) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !up.CheckOrigin(r) {
			log.Printf("WebSocket /ws/events rejected: origin %q not allowed", r.Header.Get("Origin"))
			http.Error(w, "Forbidden: origin not allowed", http.StatusForbidden)
			return
		}
		claims, protocol, err := authenticateWS(r, v)
		if err == nil && auth.SubjectFromClaims(claims) == "" {
			err = errWSInvalidToken
		}
		if err != nil {
			http.Error(w, "Unauthorized: "+err.Error(), http.StatusUnauthorized)
			return
		}
		conn, err := up.Upgrade(w, r, http.Header{"Sec-Websocket-Protocol": {protocol}})
		if err != nil {
			log.Println("Upgrade error:", err)
			return
		}
		reg.Register(auth.SubjectFromClaims(claims), conn)
	})
}
