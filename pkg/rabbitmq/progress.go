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

// notifyConnClose registers the close watcher's receiver; a seam so tests can hand back a
// receiver they control. amqp091-go closes the receiver immediately when the connection is
// already closed, so a watcher armed late still forgets the entries it was armed for.
var notifyConnClose = func(conn *amqp.Connection) chan *amqp.Error {
	return conn.NotifyClose(make(chan *amqp.Error, 1))
}

// watcherDone, when set, is called as a connection's watcher goroutine exits (test seam).
var watcherDone func(conn *amqp.Connection)

// watcherLifecycle, when set, is told as a connection watcher goroutine starts (true, called
// from trackConsumer under the registry lock) and as it exits (false). Test seam: export_test.go
// installs it once in init, before any goroutine runs, and never changes it, so tests can
// count watchers (AwaitConsumerWatchers) while production carries no counting state. Shutdown
// never waits on watchers, so nothing in production needs them bounded.
var watcherLifecycle func(started bool)

// releaseConnHook, when set, runs inside releaseConn between dropping the consumers and
// dropping the watched mark (test seam: lets a test interleave a trackConsumer there).
var releaseConnHook func()

func trackConsumer(c *rabbitConsumer) {
	consumerRegistry.mu.Lock()
	defer consumerRegistry.mu.Unlock()
	if _, ok := consumerRegistry.watched[c.conn]; !ok {
		consumerRegistry.watched[c.conn] = struct{}{}
		closed := notifyConnClose(c.conn)
		// Captured here, under the lock and on the arming goroutine: a watcher outliving the
		// test that armed it must not read the package seam when it exits, or it races the
		// next test that swaps the seam.
		done := watcherDone
		lifecycle := watcherLifecycle
		if lifecycle != nil {
			lifecycle(true)
		}
		go func(conn *amqp.Connection) {
			if lifecycle != nil {
				defer lifecycle(false)
			}
			for range closed { // drained until the library closes it on any connection close
			}
			releaseConn(conn)
			if done != nil {
				done(conn)
			}
		}(c.conn)
	}
	set := consumerRegistry.byConn[c.conn]
	if set == nil {
		set = map[*rabbitConsumer]struct{}{}
		consumerRegistry.byConn[c.conn] = set
	}
	set[c] = struct{}{}
}

// releaseConn drops conn's consumers and its watched mark in one critical section, so a
// trackConsumer racing the close either lands before (and is forgotten) or after (and re-arms
// a watcher, which fires at once because the connection is closed).
func releaseConn(conn *amqp.Connection) {
	consumerRegistry.mu.Lock()
	defer consumerRegistry.mu.Unlock()
	delete(consumerRegistry.byConn, conn)
	if releaseConnHook != nil {
		releaseConnHook()
	}
	delete(consumerRegistry.watched, conn)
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
