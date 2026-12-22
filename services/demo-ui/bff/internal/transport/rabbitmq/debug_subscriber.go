package rabbitmq

import (
	"fmt"
	"log/slog"
	"sync"
)

// DebugSubscriber runs the debug consumer (the '#' bindings that copy every
// message of the system to the debug console) only while a debug client is
// connected. Nobody connected means no queue, no bindings and no deliveries at
// the broker, instead of a permanent copy of all traffic that is decoded and
// thrown away.
//
// Reconcile is idempotent and serialised: it compares the wanted state (active)
// with the running consumer and starts or stops one. A DebugConsumer is
// single-use, so each start builds a fresh one. A start failure is logged and
// retried at the next Reconcile (the hub calls it for every client that
// registers and when the last one leaves).
type DebugSubscriber struct {
	active      func() bool
	exchange    string
	newConsumer func() *DebugConsumer
	start       func(*DebugConsumer, string) error

	mu     sync.Mutex
	cur    *DebugConsumer
	done   chan struct{} // closed to end cur's lost forwarder
	closed bool
	// starting is true while a start runs outside the mutex.
	starting bool
	// pending is set by a Reconcile skipped because a start was in flight.
	pending bool
	lost    chan error
	// closing holds one channel per detached consumer whose Stop has not yet
	// returned; Stop waits for them so shutdown ends after every close.
	closing map[chan struct{}]struct{}

	// onWaitClosing, when set (tests only), is called by Stop just before it
	// blocks on a detached consumer's close.
	onWaitClosing func()
}

// NewDebugSubscriber builds a subscriber over client that broadcasts to b while
// active reports true. start subscribes a consumer to exchange (normally
// (*DebugConsumer).StartSubscribing).
func NewDebugSubscriber(client *Client, b Broadcaster, active func() bool, start func(*DebugConsumer, string) error, exchange string) *DebugSubscriber {
	return &DebugSubscriber{
		active:      active,
		exchange:    exchange,
		newConsumer: func() *DebugConsumer { return NewDebugConsumer(client, b) },
		start:       start,
		lost:        make(chan error, 1),
	}
}

// Lost receives one error when the broker drops a running debug subscription
// (not when Reconcile or Stop ends one). The channel is never closed.
func (s *DebugSubscriber) Lost() <-chan error { return s.lost }

// Reconcile starts the consumer when a client is connected and none runs, and
// stops it when none is connected and one runs.
//
// The mutex is not held across the (possibly slow) broker start or the slow
// consumer Stop: a Reconcile that finds a start in flight returns at once
// (remembering that it did, in pending), and the in-flight one re-reads the
// wanted state when its start returns, so a change that arrived meanwhile is
// applied then. If that start failed and a Reconcile was skipped meanwhile, the
// start is retried once more, so a client that registered during a failing
// start is not left with nothing running; the retry is bounded to one per
// Reconcile call, so a broker that stays down never causes a hot loop. Stop
// therefore never waits for a slow start.
//
// Duplicate window: detachLocked forgets the consumer at once, but the
// consumer keeps forwarding deliveries until its own Stop closes its stop
// channel, which happens after the mutex is released. If a client leaves and
// another joins in that window, the new consumer starts while the old one still
// forwards, so a debug message can be broadcast twice (the queues are
// exclusive and separate, so each consumer receives its own copy). This is
// accepted: the window is the length of one Stop call, the duplicate only
// reaches the debug feed, and a "detached" flag checked before each broadcast
// could not remove a message the old loop already took, so it would add
// synchronisation to the per-message path without closing the window.
func (s *DebugSubscriber) Reconcile() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.starting {
		s.pending = true
		return
	}
	retried := false
	for {
		want := !s.closed && s.active()
		switch {
		case want && s.cur == nil:
			dc := s.newConsumer()
			s.pending = false
			if err := s.startUnlocked(dc); err != nil {
				slog.Error("debug subscriber: failed to start the debug consumer", "error", err)
				if s.pending && !retried {
					retried = true
					continue
				}
				return
			}
			slog.Info("debug subscriber: debug consumer started")
			s.cur, s.done = dc, make(chan struct{})
			go s.forwardLost(dc, s.done)
			// Loop: a client may have left, or Stop run, during the start.
		case !want && s.cur != nil:
			dc, fin := s.detachLocked()
			s.mu.Unlock()
			s.stopDetached(dc, fin)
			s.mu.Lock()
			return
		default:
			return
		}
	}
}

// startUnlocked runs s.start for dc with the mutex released, and returns with
// it held again and starting cleared, whatever start does: a panic in start is
// recovered and returned as an error (after stopping dc, which may hold a
// half-opened channel), so the subscriber is never wedged and the caller's
// deferred Unlock always finds the mutex locked. The caller holds s.mu.
func (s *DebugSubscriber) startUnlocked(dc *DebugConsumer) (err error) {
	s.starting = true
	s.mu.Unlock()
	defer func() {
		if r := recover(); r != nil {
			dc.Stop()
			err = fmt.Errorf("debug consumer start panicked: %v", r)
		}
		s.mu.Lock()
		s.starting = false
	}()
	return s.start(dc, s.exchange)
}

// Stop ends the running consumer and makes every later Reconcile a no-op. It
// does not wait for a start in flight (that Reconcile sees closed when its
// start returns and stops the consumer it just built), but it does wait for
// every consumer a Reconcile had already detached and is still closing, so
// when Stop returns none of those is still forwarding.
func (s *DebugSubscriber) Stop() {
	s.mu.Lock()
	s.closed = true
	dc, fin := s.detachLocked()
	others := make([]chan struct{}, 0, len(s.closing))
	for c := range s.closing {
		if c != fin {
			others = append(others, c)
		}
	}
	s.mu.Unlock()
	if dc != nil {
		s.stopDetached(dc, fin)
	}
	for _, c := range others {
		if s.onWaitClosing != nil {
			s.onWaitClosing()
		}
		<-c
	}
}

// stopDetached stops a consumer that is no longer reachable from s, with s.mu
// released, then signals fin so a waiting Stop can return.
func (s *DebugSubscriber) stopDetached(dc *DebugConsumer, fin chan struct{}) {
	// Deferred so a panic in dc.Stop still releases a waiting Stop.
	defer func() {
		s.mu.Lock()
		delete(s.closing, fin)
		s.mu.Unlock()
		close(fin)
	}()
	dc.Stop()
	slog.Info("debug subscriber: debug consumer stopped")
}

// detachLocked forgets the running consumer and returns it for the caller to
// pass to stopDetached after releasing the mutex (the broker channel close can
// be slow), with the channel stopDetached closes when done; both are nil when
// none runs. s.mu is held.
func (s *DebugSubscriber) detachLocked() (*DebugConsumer, chan struct{}) {
	dc := s.cur
	if dc == nil {
		return nil, nil
	}
	close(s.done)
	s.cur, s.done = nil, nil
	fin := make(chan struct{})
	if s.closing == nil {
		s.closing = make(map[chan struct{}]struct{})
	}
	s.closing[fin] = struct{}{}
	return dc, fin
}

// forwardLost relays dc's broker-drop signal to Lost until done closes.
func (s *DebugSubscriber) forwardLost(dc *DebugConsumer, done <-chan struct{}) {
	select {
	case err := <-dc.Lost():
		select {
		case s.lost <- err:
		default:
		}
	case <-done:
	}
}
