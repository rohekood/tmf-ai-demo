package events

import (
	"context"
	"log"
	"slices"
	"sync"
	"time"
	"tmf/pkg/rabbitmq"

	"github.com/gorilla/websocket"
)

// writeTimeout bounds one event write to a client.
const writeTimeout = 10 * time.Second

// Hub routes events to the WebSocket connections of their user. A user (the
// token's sub) may have several connections (one per browser tab); every one of
// them receives the user's events.
type Hub struct {
	// clients maps a routing id (the sub claim) to its connections; the value
	// is the connection's write lock (gorilla allows one concurrent writer).
	clients map[string]map[*websocket.Conn]*sync.Mutex
	mu      sync.RWMutex
}

var fatalf = log.Fatalf

func NewHub() *Hub {
	return &Hub{
		clients: make(map[string]map[*websocket.Conn]*sync.Mutex),
	}
}

// Register adds a connection under the routing id. Existing connections of the
// same id stay registered (multiple tabs).
func (h *Hub) Register(id string, conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.clients[id] == nil {
		h.clients[id] = make(map[*websocket.Conn]*sync.Mutex)
	}
	h.clients[id][conn] = &sync.Mutex{}
	log.Printf("WS Client registered: %s", id)
}

// Unregister removes one connection of the routing id.
func (h *Hub) Unregister(id string, conn *websocket.Conn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	conns, ok := h.clients[id]
	if !ok {
		return
	}
	if _, ok := conns[conn]; !ok {
		return
	}
	delete(conns, conn)
	if len(conns) == 0 {
		delete(h.clients, id)
	}
	log.Printf("WS Client unregistered: %s", id)
}

func (h *Hub) StartConsumer(rmq rabbitmq.Consumer) {
	// Subscribe to ALL events needed for UI
	// In production, might need specific queues. wildcards on topic exchange.
	err := rmq.Subscribe("evt.#", h.HandleEvent)
	if err != nil {
		fatalf("Failed to start BFF consumer: %v", err)
	}
}

// routingIDs returns the ids an event is addressed to: the user (X-User-ID, as
// the consumer's typed ContextKeyUserID, or the raw header / "user" keys) and
// the correlation id (X-Correlation-ID), without duplicates. Connections are
// registered under the sub, so user routing is the real path; correlation
// routing is kept for events whose correlation id is the user's sub.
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
		rabbitmq.ContextKeyCorrelationID, rabbitmq.Key(rabbitmq.HeaderCorrelationID),
	} {
		add(ctx.Value(k))
	}
	return ids
}

// HandleEvent forwards the event to every connection of the user it is
// addressed to. A connection that fails to write is dropped and does not fail
// the message: the others already received it and a redelivery would duplicate.
func (h *Hub) HandleEvent(ctx context.Context, payload []byte) error {
	type target struct {
		id   string
		conn *websocket.Conn
		mu   *sync.Mutex
	}
	var targets []target
	h.mu.RLock()
	for _, id := range routingIDs(ctx) {
		for conn, mu := range h.clients[id] {
			targets = append(targets, target{id, conn, mu})
		}
	}
	h.mu.RUnlock()

	for _, t := range targets {
		t.mu.Lock()
		_ = t.conn.SetWriteDeadline(time.Now().Add(writeTimeout))
		err := t.conn.WriteMessage(websocket.TextMessage, payload)
		t.mu.Unlock()
		if err != nil {
			log.Printf("WS write to %s failed, dropping connection: %v", t.id, err)
			h.Unregister(t.id, t.conn)
			_ = t.conn.Close()
		}
	}
	return nil
}
