package rabbitmq

import (
	"sync"

	amqp "github.com/rabbitmq/amqp091-go"
)

// consumerRegistry remembers the consumers created on each connection so the Supervisor can
// report whether they are still receiving deliveries without every service threading its
// consumers through. Consumers leave it on Close, and a connection's entry is dropped when the
// connection closes (watched once per connection), so an unsupervised connection that is lost
// without closing its consumers cannot pin the entry.
var consumerRegistry = struct {
	mu      sync.Mutex
	byConn  map[*amqp.Connection]map[*rabbitConsumer]struct{}
	watched map[*amqp.Connection]struct{}
}{
	byConn:  map[*amqp.Connection]map[*rabbitConsumer]struct{}{},
	watched: map[*amqp.Connection]struct{}{},
}

func trackConsumer(c *rabbitConsumer) {
	consumerRegistry.mu.Lock()
	defer consumerRegistry.mu.Unlock()
	if _, ok := consumerRegistry.watched[c.conn]; !ok {
		consumerRegistry.watched[c.conn] = struct{}{}
		closed := c.conn.NotifyClose(make(chan *amqp.Error, 1))
		go func(conn *amqp.Connection) {
			for range closed { // drained until the library closes it on any connection close
			}
			forgetConsumers(conn)
			consumerRegistry.mu.Lock()
			delete(consumerRegistry.watched, conn)
			consumerRegistry.mu.Unlock()
		}(c.conn)
	}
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
