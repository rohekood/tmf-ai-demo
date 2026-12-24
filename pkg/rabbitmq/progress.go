package rabbitmq

import (
	"sync"

	amqp "github.com/rabbitmq/amqp091-go"
)

// consumerRegistry remembers the consumers created on each connection so the Supervisor can
// report whether they are still receiving deliveries without every service threading its
// consumers through. Consumers leave it on Close; a lost connection's entry is dropped by the
// Supervisor.
var consumerRegistry = struct {
	mu     sync.Mutex
	byConn map[*amqp.Connection]map[*rabbitConsumer]struct{}
}{byConn: map[*amqp.Connection]map[*rabbitConsumer]struct{}{}}

func trackConsumer(c *rabbitConsumer) {
	consumerRegistry.mu.Lock()
	defer consumerRegistry.mu.Unlock()
	set := consumerRegistry.byConn[c.conn]
	if set == nil {
		set = map[*rabbitConsumer]struct{}{}
		consumerRegistry.byConn[c.conn] = set
	}
	set[c] = struct{}{}
}

func untrackConsumer(c *rabbitConsumer) {
	consumerRegistry.mu.Lock()
	defer consumerRegistry.mu.Unlock()
	delete(consumerRegistry.byConn[c.conn], c)
	if len(consumerRegistry.byConn[c.conn]) == 0 {
		delete(consumerRegistry.byConn, c.conn)
	}
}

// forgetConsumers drops every consumer tracked on conn (the connection was lost).
func forgetConsumers(conn *amqp.Connection) {
	consumerRegistry.mu.Lock()
	defer consumerRegistry.mu.Unlock()
	delete(consumerRegistry.byConn, conn)
}

// consumersStopped reports whether a consumer on conn lost its delivery stream.
func consumersStopped(conn *amqp.Connection) bool {
	consumerRegistry.mu.Lock()
	defer consumerRegistry.mu.Unlock()
	for c := range consumerRegistry.byConn[conn] {
		if c.stopped.Load() {
			return true
		}
	}
	return false
}
