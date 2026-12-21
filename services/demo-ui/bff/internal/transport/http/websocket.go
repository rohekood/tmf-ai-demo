package http

import (
	"encoding/json"
	"log"
	"net/http"
	"sync"
	"time"

	"tmf/services/demo-ui/bff/internal/auth"

	"github.com/gorilla/websocket"
)

// Client represents a connected WebSocket client
type Client struct {
	hub  *Hub
	conn *websocket.Conn
	send chan []byte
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
}

// defaultPingPeriod keeps connections alive well inside the 60s read deadline.
const defaultPingPeriod = 54 * time.Second

func NewHub() *Hub {
	return &Hub{
		broadcast:  make(chan []byte),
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

func (h *Hub) Run() {
	for {
		select {
		case client := <-h.register:
			h.clients[client] = true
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
				delete(h.clients, client)
				close(client.send)
			}

		case message := <-h.broadcast:
			// Add to buffer
			h.addToBuffer(message)

			// Broadcast to all clients
			for client := range h.clients {
				select {
				case client.send <- message:
				default:
					close(client.send)
					delete(h.clients, client)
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

// Broadcast sends a message to all connected clients
func (h *Hub) Broadcast(msg any) {
	bytes, err := json.Marshal(msg)
	if err != nil {
		log.Printf("Error marshaling broadcast message: %v", err)
		return
	}
	h.broadcast <- bytes
}

// ServeWs handles websocket requests from peers
// Validates JWT from Sec-WebSocket-Protocol header before upgrading
func (h *Hub) ServeWs(w http.ResponseWriter, r *http.Request) {
	if !h.upgrader.CheckOrigin(r) {
		log.Printf("WebSocket /ws/debug rejected: origin %q not allowed", r.Header.Get("Origin"))
		http.Error(w, "Forbidden: origin not allowed", http.StatusForbidden)
		return
	}

	// Validate JWT if validator is configured (the BFF always configures one)
	var selectedProtocol string
	if h.tokenValidator != nil {
		var err error
		if _, selectedProtocol, err = authenticateWS(r, h.tokenValidator); err != nil {
			log.Printf("WebSocket connection rejected: %v", err)
			http.Error(w, "Unauthorized: "+err.Error(), http.StatusUnauthorized)
			return
		}
	}

	// Create custom response header to confirm the selected protocol
	var responseHeader http.Header
	if selectedProtocol != "" {
		responseHeader = http.Header{}
		responseHeader.Set("Sec-WebSocket-Protocol", selectedProtocol)
	}

	conn, err := h.upgrader.Upgrade(w, r, responseHeader)
	if err != nil {
		log.Println(err)
		return
	}

	client := &Client{hub: h, conn: conn, send: make(chan []byte, 256)}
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
		c.hub.unregister <- c
		_ = c.conn.Close()
	}()

	c.conn.SetReadLimit(512)
	_ = c.conn.SetReadDeadline(time.Now().UTC().Add(60 * time.Second))
	c.conn.SetPongHandler(func(string) error { _ = c.conn.SetReadDeadline(time.Now().UTC().Add(60 * time.Second)); return nil })

	for {
		_, _, err := c.conn.ReadMessage()
		if err != nil {
			if websocket.IsUnexpectedCloseError(err, websocket.CloseGoingAway, websocket.CloseAbnormalClosure) {
				log.Printf("error: %v", err)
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
