package rabbitmq

import (
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// A consumer registering on a connection after its watcher released it must re-arm a watcher
// (the connection is closed, so the new receiver is closed at once) and be forgotten again.
func TestTrackConsumerAfterConnReleaseRearmsWatcher(t *testing.T) {
	conn := &amqp.Connection{}
	arms := 0
	origNotify := notifyConnClose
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
		notifyConnClose = origNotify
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

// A trackConsumer arriving between releaseConn's two deletions must not slip in: the release is
// one critical section, so the racing trackConsumer blocks until it ends and then re-arms a
// watcher. If the release were split into separate lock scopes, the racing call would find the
// watched mark still set, skip re-arming, and its entry would leak after the mark is deleted.
func TestReleaseConnIsAtomicAgainstRacingTrackConsumer(t *testing.T) {
	conn := &amqp.Connection{}
	var arms atomic.Int32
	origNotify := notifyConnClose
	done := make(chan struct{}, 2)
	notifyConnClose = func(*amqp.Connection) chan *amqp.Error {
		ch := make(chan *amqp.Error, 1)
		if arms.Add(1) > 1 {
			close(ch)
		}
		return ch
	}
	watcherDone = func(*amqp.Connection) { done <- struct{}{} }

	racerDone := make(chan struct{})
	ranInside := false
	releaseConnHook = func() {
		releaseConnHook = nil // one-shot: runs under the registry lock, so the write is safe
		go func() {
			trackConsumer(&rabbitConsumer{conn: conn})
			close(racerDone)
		}()
		select {
		case <-racerDone: // got through while the release held the lock: not atomic
			ranInside = true
		case <-time.After(200 * time.Millisecond): // blocked on the lock, as it must be
		}
	}
	t.Cleanup(func() {
		notifyConnClose = origNotify
		watcherDone = nil
		releaseConnHook = nil
	})

	trackConsumer(&rabbitConsumer{conn: conn})
	releaseConn(conn)
	if ranInside {
		t.Fatal("trackConsumer ran in the middle of releaseConn")
	}
	<-racerDone
	if arms.Load() != 2 {
		t.Fatalf("arms = %d, want the racing consumer to re-arm a watcher", arms.Load())
	}
	<-done // the first watcher is not running (receiver never closed); the re-armed one fires
	if TrackedConsumerConns() != 0 {
		t.Fatal("entry added by the racing trackConsumer leaked")
	}
}
