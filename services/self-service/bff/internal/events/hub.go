package events

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"
	"tmf/pkg/rabbitmq"
	"tmf/services/self-service/bff/internal/logx"

	"github.com/gorilla/websocket"
)

// writeTimeout bounds one event write to a client.
const writeTimeout = 10 * time.Second

// closeWriteTimeout bounds writing the close frame to a client being dropped.
const closeWriteTimeout = time.Second

// sendQueueSize bounds the events buffered for one connection. A client that
// falls this far behind is dropped rather than allowed to hold memory or
// slow the consumer.
const sendQueueSize = 64

// client is one registered connection with its bounded send queue. A single
// writer goroutine drains the queue, so a stalled connection only delays
// itself (gorilla allows one concurrent writer per connection).
type client struct {
	conn *websocket.Conn
	send chan []byte
	done chan struct{}
	once sync.Once
}

func (c *client) stop() { c.once.Do(func() { close(c.done) }) }

// Hub routes events to the WebSocket connections of their user. A user (the
// token's sub) may have several connections (one per browser tab); every one of
// them receives the user's events.
type Hub struct {
	// clients maps a routing id (the sub claim) to its connections.
	clients   map[string]map[*websocket.Conn]*client
	mu        sync.RWMutex
	queueSize int
}

var fatalf = logx.Fatalf

func NewHub() *Hub {
	return &Hub{
		clients:   make(map[string]map[*websocket.Conn]*client),
		queueSize: sendQueueSize,
	}
}

// Register adds a connection under the routing id and starts its writer.
// Existing connections of the same id stay registered (multiple tabs);
// registering the same connection twice is a no-op.
func (h *Hub) Register(id string, conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clients[id] == nil {
		h.clients[id] = make(map[*websocket.Conn]*client)
	}
	if _, ok := h.clients[id][conn]; ok {
		return
	}
	c := &client{conn: conn, send: make(chan []byte, h.queueSize), done: make(chan struct{})}
	h.clients[id][conn] = c
	go h.writeLoop(id, c)
	slog.Info("WS Client registered", "client_id", id)
}

// writeLoop writes the queued events of one connection until it is
// unregistered or a write fails (then the connection is dropped).
func (h *Hub) writeLoop(id string, c *client) {
	for {
		select {
		case <-c.done:
			return
		case msg := <-c.send:
			_ = c.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
			if err := c.conn.WriteMessage(websocket.TextMessage, msg); err != nil {
				slog.Warn("WS write failed, dropping connection", "client_id", id, "error", err)
				h.drop(id, c)
				return
			}
		}
	}
}

// drop unregisters and closes a connection.
func (h *Hub) drop(id string, c *client) {
	h.Unregister(id, c.conn)
	_ = c.conn.Close()
}

// dropOverflow drops a client whose queue is full. It first sends a close frame
// (1013, try again later) so the browser sees a clean close instead of an
// abnormal 1006. WriteControl is safe to call concurrently with the writer but
// waits for a write in progress, which on a stalled client lasts until its
// write deadline; so it runs in its own goroutine, bounded by closeWriteTimeout,
// and never delays the consumer. The goroutine always ends: the frame is sent or
// times out, then the connection is closed.
func (h *Hub) dropOverflow(id string, c *client) {
	h.Unregister(id, c.conn)
	go func() {
		_ = c.conn.WriteControl(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseTryAgainLater, "send queue full"),
			time.Now().Add(closeWriteTimeout))
		_ = c.conn.Close()
	}()
}

// Unregister removes one connection of the routing id and stops its writer.
func (h *Hub) Unregister(id string, conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	conns, ok := h.clients[id]
	if !ok {
		return
	}
	c, ok := conns[conn]
	if !ok {
		return
	}
	c.stop()
	delete(conns, conn)
	if len(conns) == 0 {
		delete(h.clients, id)
	}
	slog.Info("WS Client unregistered", "client_id", id)
}

func (h *Hub) StartConsumer(rmq rabbitmq.Consumer) {
	// Subscribe to ALL events needed for UI
	// In production, might need specific queues. wildcards on topic exchange.
	err := rmq.Subscribe("evt.#", h.HandleEvent)
	if err != nil {
		fatalf("Failed to start BFF consumer: %v", err)
	}
}

// routingIDs returns the ids an event is addressed to: the user it originated
// from (X-User-ID, as the consumer's typed ContextKeyUserID, or the raw header
// / "user" keys), without duplicates. Connections are registered under the
// authenticated sub.
//
// The correlation id is deliberately NOT a routing id: a client controls
// X-Correlation-ID on its own requests, so routing on it would let one user
// inject events into the stream of any user whose sub they put there. The
// user id is set by the BFF from the validated token, so it is trusted.
func routingIDs(ctx context.Context) []string {
	var ids []string
	add := func(v any) {
		if id, ok := v.(string); ok && id != "" && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	for _, k := range []any{
		rabbitmq.ContextKeyUserID, rabbitmq.Key(rabbitmq.HeaderUserID),
		rabbitmq.ContextKeyUser, rabbitmq.Key(rabbitmq.HeaderUser),
	} {
		add(ctx.Value(k))
	}
	return ids
}

// HandleEvent queues the event on every connection of the user it is
// addressed to and returns without waiting for any write. A connection whose
// queue is full (a stalled client) is dropped and closed, so it never delays
// the others or the consumer; it does not fail the message either: the others
// already received it and a redelivery would duplicate.
func (h *Hub) HandleEvent(ctx context.Context, payload []byte) error {
	type target struct {
		id string
		c  *client
	}
	var targets []target
	h.mu.RLock()
	for _, id := range routingIDs(ctx) {
		for _, c := range h.clients[id] {
			targets = append(targets, target{id, c})
		}
	}
	h.mu.RUnlock()

	for _, t := range targets {
		select {
		case t.c.send <- payload:
		default:
			slog.Warn("WS send queue is full, dropping connection", "client_id", t.id)
			h.dropOverflow(t.id, t.c)
		}
	}
	return nil
}
