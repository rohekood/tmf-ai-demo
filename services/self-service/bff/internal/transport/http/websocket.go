package http

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"tmf/services/self-service/bff/internal/auth"

	"github.com/gorilla/websocket"
	"golang.org/x/time/rate"
)

// Client represents a connected WebSocket client
type Client struct {
	hub  *Hub
	conn *websocket.Conn
	send chan []byte
	// msgLimit bounds the data frames the peer sends (nil = unlimited)
	msgLimit *rate.Limiter
	// stopExpiry cancels the close-at-token-expiry timer (nil in tests)
	stopExpiry func() bool
}

// Hub maintains the set of active clients and broadcasts messages
type Hub struct {
	// Registered clients
	clients map[*Client]bool
	// Inbound messages from the system to be broadcast
	broadcast chan []byte
	// Register requests from the clients
	register chan *Client
	// Unregister requests from clients
	unregister chan *Client
	// Buffered recent messages for new clients
	buffer      [][]byte
	bufferMutex sync.RWMutex
	bufferSize  int
	// Token validator for JWT authentication
	tokenValidator auth.TokenValidator
	// upgrader enforces the origin policy (same-origin unless allowlisted)
	upgrader *websocket.Upgrader
	// pingPeriod is how often writePump pings the peer (tests shorten it)
	pingPeriod time.Duration
	// active is the number of registered clients, owned by Run and read by any
	// goroutine through Active, so producers can skip the work of building a
	// debug message when nobody would receive it.
	active atomic.Int32
	// dropped counts messages Broadcast discarded because the broadcast queue
	// was full (Run could not keep up); see Dropped.
	dropped atomic.Uint64
	// activityHook, when set, is called (in its own goroutine) each time the
	// hub gains a client or loses its last one; it re-reads Active. It must be
	// idempotent and cheap: it also runs for every registration, not only the
	// first, so a failed start of the debug consumer is retried when the next
	// client connects.
	activityHook func()
	// limiter limits each client's data frames (nil = unlimited)
	limiter *RateLimiter
}

// broadcastQueueSize is how many marshaled messages may wait for Run before
// Broadcast starts dropping them rather than blocking the request goroutine.
const broadcastQueueSize = 256

// defaultPingPeriod keeps connections alive well inside the 60s read deadline.
const defaultPingPeriod = 54 * time.Second

func NewHub() *Hub {
	return &Hub{
		broadcast:  make(chan []byte, broadcastQueueSize),
		register:   make(chan *Client),
		unregister: make(chan *Client),
		clients:    make(map[*Client]bool),
		buffer:     make([][]byte, 0, 50), // Keep last 50 messages
		bufferSize: 50,
		pingPeriod: defaultPingPeriod,
		upgrader:   NewWSUpgrader(nil),
	}
}

// SetTokenValidator sets the JWT token validator for WebSocket authentication
func (h *Hub) SetTokenValidator(v auth.TokenValidator) {
	h.tokenValidator = v
}

// SetAllowedOrigins sets the exact browser origins allowed to open /ws/debug in
// addition to the same origin. Call it before serving.
func (h *Hub) SetAllowedOrigins(origins []string) {
	h.upgrader = NewWSUpgrader(origins)
}

// SetRateLimiter limits the data frames each /ws/debug client may send. Call it
// before serving.
func (h *Hub) SetRateLimiter(rl *RateLimiter) { h.limiter = rl }

// SetActivityHook registers fn to be called, in a new goroutine, whenever the
// hub gains a client or loses its last one. fn should read Active for the
// current state. Call it before Run starts.
func (h *Hub) SetActivityHook(fn func()) {
	h.activityHook = fn
}

// Active reports whether at least one debug client is connected. It is a cheap
// atomic read, safe to call from any goroutine.
func (h *Hub) Active() bool {
	return h.active.Load() > 0
}

// Dropped returns how many messages Broadcast discarded because the broadcast
// queue was full.
func (h *Hub) Dropped() uint64 {
	return h.dropped.Load()
}

// addClient and removeClient run on the Run goroutine only.
func (h *Hub) addClient(c *Client) {
	h.clients[c] = true
	h.active.Add(1)
	if h.activityHook != nil {
		go h.activityHook()
	}
}

func (h *Hub) removeClient(c *Client) {
	delete(h.clients, c)
	close(c.send)
	if h.active.Add(-1) == 0 && h.activityHook != nil {
		go h.activityHook()
	}
}

func (h *Hub) Run() {
	for {
		select {
		case client := <-h.register:
			h.addClient(client)
			// Send buffered messages to new client
			h.bufferMutex.RLock()
			for _, msg := range h.buffer {
				select {
				case client.send <- msg:
				default:
				}
			}
			h.bufferMutex.RUnlock()

		case client := <-h.unregister:
			if _, ok := h.clients[client]; ok {
				h.removeClient(client)
			}

		case message := <-h.broadcast:
			// Add to buffer
			h.addToBuffer(message)

			// Broadcast to all clients
			for client := range h.clients {
				select {
				case client.send <- message:
				default:
					h.removeClient(client)
				}
			}
		}
	}
}

// addToBuffer adds a message to the circular buffer
func (h *Hub) addToBuffer(msg []byte) {
	h.bufferMutex.Lock()
	defer h.bufferMutex.Unlock()

	if len(h.buffer) >= h.bufferSize {
		// Remove oldest
		h.buffer = h.buffer[1:]
	}
	h.buffer = append(h.buffer, msg)
}

// Broadcast sends a message to all connected clients. It never blocks the
// caller: with no client connected it does nothing (not even the JSON
// encoding), and when the broadcast queue is full the message is dropped and
// counted (see Dropped).
func (h *Hub) Broadcast(msg any) {
	if !h.Active() {
		return
	}
	bytes, err := json.Marshal(msg)
	if err != nil {
		slog.Error("Error marshaling broadcast message", "error", err)
		return
	}
	select {
	case h.broadcast <- bytes:
	default:
		// Log the first drop and then every power of two, not every message.
		if n := h.dropped.Add(1); n&(n-1) == 0 {
			slog.Warn("debug hub: broadcast queue full, messages dropped", "dropped_total", n)
		}
	}
}

// ServeWs handles websocket requests from peers
// Validates JWT from Sec-WebSocket-Protocol header before upgrading (fails
// closed when no validator is configured) and closes the socket at token expiry.
func (h *Hub) ServeWs(w http.ResponseWriter, r *http.Request) {
	if !h.upgrader.CheckOrigin(r) {
		slog.Warn("WebSocket /ws/debug rejected: origin not allowed", "origin", r.Header.Get("Origin"))
		http.Error(w, "Forbidden: origin not allowed", http.StatusForbidden)
		return
	}

	// Fail closed: without a validator authenticateWS rejects every request.
	claims, err := authenticateWS(r, h.tokenValidator)
	if err != nil {
		slog.Warn("WebSocket connection rejected", "error", err)
		http.Error(w, "Unauthorized: "+err.Error(), http.StatusUnauthorized)
		return
	}

	conn, err := h.upgrader.Upgrade(w, r, nil)
	if err != nil {
		slog.Error("WebSocket upgrade error", "error", err)
		return
	}

	client := &Client{hub: h, conn: conn, send: make(chan []byte, 256), msgLimit: h.limiter.messageLimiter(), stopExpiry: closeAtExpiry(conn, claims)}
	client.hub.register <- client

	// Allow collection of memory referenced by the caller by doing all work in
	// new goroutines.
	go client.writePump()
	go client.readPump()
}

// readPump pumps messages from the websocket connection to the hub.
// For the debug view, clients mostly just listen, but we keep this for pong handling.
func (c *Client) readPump() {
	defer func() {
		if c.stopExpiry != nil {
			c.stopExpiry()
		}
		c.hub.unregister <- c
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(512)
	_ = c.conn.SetReadDeadline(time.Now().UTC().Add(60 * time.Second))
	c.conn.SetPongHandler(func(string) error { _ = c.conn.SetReadDeadline(time.Now().UTC().Add(60 * time.Second)); return nil })

	for {
		_, _, err := c.conn.ReadMessage()
		if err == nil && c.hub.limiter.closeIfOverMessageLimit(c.conn, c.msgLimit) {
			break
		}
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				slog.Error("WebSocket read error", "error", err)
			}
			break
		}
	}
}

// writePump pumps messages from the hub to the websocket connection.
func (c *Client) writePump() {
	ticker := time.NewTicker(c.hub.pingPeriod)
	defer func() {
		ticker.Stop()
		_ = c.conn.Close()
	}()

	for {
		select {
		case message, ok := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().UTC().Add(10 * time.Second))
			if !ok {
				// The hub closed the channel.
				_ = c.conn.WriteMessage(websocket.CloseMessage, []byte{})
				return
			}

			// Send each message as a separate WebSocket frame (for JSON parsing)
			if err := c.conn.WriteMessage(websocket.TextMessage, message); err != nil {
				return
			}

			// Send any queued messages as separate frames
			n := len(c.send)
			for range n {
				if err := c.conn.WriteMessage(websocket.TextMessage, <-c.send); err != nil {
					return
				}
			}
		case <-ticker.C:
			_ = c.conn.SetWriteDeadline(time.Now().UTC().Add(10 * time.Second))
			if err := c.conn.WriteMessage(websocket.PingMessage, nil); err != nil {
				return
			}
		}
	}
}
