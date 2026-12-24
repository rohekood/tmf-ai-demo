package rabbitmq

import (
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"
)

// A consumer registering on a connection after its watcher released it must re-arm a watcher
// (the connection is closed, so the new receiver is closed at once) and be forgotten again.
func TestTrackConsumerAfterConnReleaseRearmsWatcher(t *testing.T) {
	conn := &amqp.Connection{}
	arms := 0
	done := make(chan struct{}, 2)
	notifyConnClose = func(*amqp.Connection) chan *amqp.Error {
		arms++
		ch := make(chan *amqp.Error, 1)
		if arms > 1 {
			close(ch) // already-closed connection: library closes the receiver immediately
		}
		return ch
	}
	watcherDone = func(*amqp.Connection) { done <- struct{}{} }
	t.Cleanup(func() {
		notifyConnClose = func(c *amqp.Connection) chan *amqp.Error {
			return c.NotifyClose(make(chan *amqp.Error, 1))
		}
		watcherDone = nil
	})

	trackConsumer(&rabbitConsumer{conn: conn})
	if arms != 1 {
		t.Fatalf("arms = %d, want 1", arms)
	}
	releaseConn(conn) // the first watcher's close handling, run synchronously
	if TrackedConsumerConns() != 0 {
		t.Fatal("entries survived release")
	}

	trackConsumer(&rabbitConsumer{conn: conn}) // lands after the release
	if arms != 2 {
		t.Fatalf("arms = %d, want a re-armed watcher", arms)
	}
	<-done // the re-armed watcher fired on the closed receiver
	if TrackedConsumerConns() != 0 {
		t.Fatal("entry added after release was never removed")
	}
	consumerRegistry.mu.Lock()
	_, watched := consumerRegistry.watched[conn]
	consumerRegistry.mu.Unlock()
	if watched {
		t.Fatal("watched mark leaked")
	}
}
