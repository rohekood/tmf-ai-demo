package rabbitmq

import (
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
	lost     chan error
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
// The mutex is not held across the (possibly slow) broker start: a Reconcile
// that finds a start in flight returns at once, and the in-flight one re-reads
// the wanted state when its start returns, so a change that arrived meanwhile
// is applied then. Stop therefore never waits for a slow start.
func (s *DebugSubscriber) Reconcile() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.starting {
		return
	}
	for {
		want := !s.closed && s.active()
		switch {
		case want && s.cur == nil:
			dc := s.newConsumer()
			s.starting = true
			s.mu.Unlock()
			err := s.start(dc, s.exchange)
			s.mu.Lock()
			s.starting = false
			if err != nil {
				slog.Error("debug subscriber: failed to start the debug consumer", "error", err)
				return
			}
			slog.Info("debug subscriber: debug consumer started")
			s.cur, s.done = dc, make(chan struct{})
			go s.forwardLost(dc, s.done)
			// Loop: a client may have left, or Stop run, during the start.
		case !want && s.cur != nil:
			s.stopLocked()
			return
		default:
			return
		}
	}
}

// Stop ends the running consumer and makes every later Reconcile a no-op. It
// does not wait for a start in flight: that Reconcile sees closed when its
// start returns and stops the consumer it just built.
func (s *DebugSubscriber) Stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.stopLocked()
}

func (s *DebugSubscriber) stopLocked() {
	if s.cur == nil {
		return
	}
	close(s.done)
	s.cur.Stop()
	s.cur, s.done = nil, nil
	slog.Info("debug subscriber: debug consumer stopped")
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
