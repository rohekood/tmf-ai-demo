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
// retried at the next Reconcile (the next time a client connects or the last
// one leaves).
type DebugSubscriber struct {
	active      func() bool
	exchange    string
	newConsumer func() *DebugConsumer
	start       func(*DebugConsumer, string) error

	mu     sync.Mutex
	cur    *DebugConsumer
	done   chan struct{} // closed to end cur's lost forwarder
	closed bool
	lost   chan error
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
func (s *DebugSubscriber) Reconcile() {
	s.mu.Lock()
	defer s.mu.Unlock()
	want := !s.closed && s.active()
	switch {
	case want && s.cur == nil:
		dc := s.newConsumer()
		if err := s.start(dc, s.exchange); err != nil {
			slog.Error("debug subscriber: failed to start the debug consumer", "error", err)
			return
		}
		s.cur, s.done = dc, make(chan struct{})
		go s.forwardLost(dc, s.done)
	case !want && s.cur != nil:
		s.stopLocked()
	}
}

// Stop ends the running consumer and makes every later Reconcile a no-op.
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
