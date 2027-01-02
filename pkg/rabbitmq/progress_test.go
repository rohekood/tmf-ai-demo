package rabbitmq

import (
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// seamWait bounds how long a test waits for connection watchers to exit.
const seamWait = 30 * time.Second

// armSeams installs the watcher test seams for one test and guarantees no watcher goroutine
// outlives it. Watchers left by earlier tests (their connections were closed, so they are
// exiting) are awaited first, the seams are written under the registry lock that watchers read
// them under, and the cleanup closes every receiver the test handed out, waits for the watchers
// to exit, and only then restores the seams. Without this a watcher still winding down read a
// seam while the next test rewrote it, which `go test -race` flags.
//
// Package-level seams read by goroutines that can outlive a test: watcherDone (captured under
// the lock when the watcher is armed), releaseConnHook (read under the lock in releaseConn),
// notifyConnClose (read under the lock in trackConsumer, on the caller's goroutine). All three
// are only written through this helper, under that lock.
func armSeams(t *testing.T, notify func(*amqp.Connection) chan *amqp.Error, done func(*amqp.Connection), hook func()) {
	t.Helper()
	if !AwaitConsumerWatchers(seamWait) {
		t.Fatal("watchers from an earlier test are still running")
	}
	consumerRegistry.mu.Lock()
	origNotify := notifyConnClose
	notifyConnClose, watcherDone, releaseConnHook = notify, done, hook
	consumerRegistry.mu.Unlock()
	t.Cleanup(func() {
		if !AwaitConsumerWatchers(seamWait) {
			t.Error("a watcher armed by this test never exited")
		}
		consumerRegistry.mu.Lock()
		notifyConnClose, watcherDone, releaseConnHook = origNotify, nil, nil
		consumerRegistry.mu.Unlock()
	})
}

// A consumer registering on a connection after its watcher released it must re-arm a watcher
// (the connection is closed, so the new receiver is closed at once) and be forgotten again.
func TestTrackConsumerAfterConnReleaseRearmsWatcher(t *testing.T) {
	conn := &amqp.Connection{}
	arms := 0
	done := make(chan struct{}, 2)
	first := make(chan *amqp.Error, 1)
	armSeams(t, func(*amqp.Connection) chan *amqp.Error {
		arms++
		if arms == 1 {
			return first
		}
		ch := make(chan *amqp.Error, 1)
		close(ch) // already-closed connection: library closes the receiver immediately
		return ch
	}, func(*amqp.Connection) { done <- struct{}{} }, nil)
	t.Cleanup(func() { close(first) }) // runs before armSeams' wait: lets the first watcher exit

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
	done := make(chan struct{}, 2)
	first := make(chan *amqp.Error, 1)

	racerDone := make(chan struct{})
	ranInside := false
	hook := func() {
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
	armSeams(t, func(*amqp.Connection) chan *amqp.Error {
		if arms.Add(1) == 1 {
			return first
		}
		ch := make(chan *amqp.Error, 1)
		close(ch)
		return ch
	}, func(*amqp.Connection) { done <- struct{}{} }, hook)
	t.Cleanup(func() { close(first) }) // runs before armSeams' wait: lets the first watcher exit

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

// A watcher reports to the watcherDone seam that was set when it was armed, not whatever the
// seam holds when it exits: a watcher outliving its test (a real broker connection closing
// later) must not read the package variable the next test is rewriting, which `go test -race`
// flagged as a data race in TestTrackConsumerAfterConnReleaseRearmsWatcher.
func TestWatcherReportsToSeamCapturedAtArming(t *testing.T) {
	conn := &amqp.Connection{}
	closed := make(chan *amqp.Error, 1)
	armedDone := make(chan struct{}, 1)
	armSeams(t, func(*amqp.Connection) chan *amqp.Error { return closed },
		func(*amqp.Connection) { armedDone <- struct{}{} }, nil)

	trackConsumer(&rabbitConsumer{conn: conn})
	laterCalled := make(chan struct{}, 1)
	consumerRegistry.mu.Lock()
	watcherDone = func(*amqp.Connection) { laterCalled <- struct{}{} } // swapped while the watcher lives
	consumerRegistry.mu.Unlock()
	close(closed)
	select {
	case <-armedDone:
	case <-laterCalled: // the capture was reverted: fail now rather than hang on armedDone
		t.Fatal("watcher read the seam at exit instead of the one captured at arming")
	case <-time.After(5 * time.Second):
		t.Fatal("watcher never reported to the seam captured at arming")
	}
	select {
	case <-laterCalled:
		t.Fatal("watcher read the seam at exit instead of the one captured at arming")
	default:
	}
}

// A timed-out AwaitConsumerWatchers must report false and leave no goroutine behind, and a
// later wait must still succeed once the watcher count drops.
func TestAwaitConsumerWatchersTimeoutLeavesNoGoroutine(t *testing.T) {
	if !AwaitConsumerWatchers(seamWait) {
		t.Fatal("watchers from an earlier test are still running")
	}
	before := runtime.NumGoroutine()
	testWatchers.Add(1)
	released := false
	defer func() {
		if !released {
			testWatchers.Add(-1)
		}
	}()
	for i := 0; i < 20; i++ {
		if AwaitConsumerWatchers(time.Millisecond) {
			t.Fatal("wait reported success with a watcher still counted")
		}
	}
	if after := runtime.NumGoroutine(); after > before {
		t.Fatalf("timed-out waits leaked goroutines: %d before, %d after", before, after)
	}
	testWatchers.Add(-1)
	released = true
	if !AwaitConsumerWatchers(seamWait) {
		t.Fatal("wait did not succeed after the watcher exited")
	}
}
