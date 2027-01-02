package rabbitmq

import (
	"context"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

func dialFanout(t *testing.T) *amqp.Connection {
	t.Helper()
	conn, err := amqp.Dial(brokerURL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

// publishEvent publishes on exchange with key through its own connection.
func publishEvent(t *testing.T, exchange, key, body string) {
	t.Helper()
	conn := dialFanout(t)
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	err = ch.PublishWithContext(context.Background(), exchange, key, false, false,
		amqp.Publishing{Body: []byte(body), Headers: amqp.Table{"X-User-ID": "u"}})
	if err != nil {
		t.Fatal(err)
	}
}

// declareEventExchanges declares the (durable, as the services do) events exchanges and
// deletes them when the test ends: the other tests of this package share the broker and
// declare some of the same exchanges with other arguments.
func declareEventExchanges(t *testing.T) {
	t.Helper()
	ch, err := dialFanout(t).Channel()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range EventBindings {
		// Drop a leftover of another test first (deleting an absent exchange is a
		// no-op): a non-durable one would make the durable declare fail with
		// PRECONDITION_FAILED, which must not depend on the order or repeat count.
		if err := ch.ExchangeDelete(b.Exchange, false, false); err != nil {
			t.Fatal(err)
		}
		if err := ch.ExchangeDeclare(b.Exchange, "topic", true, false, false, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		conn, err := amqp.Dial(brokerURL)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = conn.Close() }()
		ch, err := conn.Channel()
		if err != nil {
			t.Error(err)
			return
		}
		for _, b := range EventBindings {
			if err := ch.ExchangeDelete(b.Exchange, false, false); err != nil {
				t.Error(err)
			}
		}
	})
}

// A non-durable exchange left under an EventBindings name by another test (as
// declareDebugExchanges does) must not make declareEventExchanges fail with
// PRECONDITION_FAILED: this proves its pre-delete. Without the pre-delete the durable
// declare inside the subtest fails.
func TestDeclareEventExchanges_ReplacesLeftoverNonDurableExchange(t *testing.T) {
	ch, err := dialFanout(t).Channel()
	if err != nil {
		t.Fatal(err)
	}
	for _, b := range EventBindings {
		if err := ch.ExchangeDeclare(b.Exchange, "topic", false, false, false, false, nil); err != nil {
			t.Fatal(err)
		}
	}
	// Safety net if the subtest fails before its own cleanup can delete them.
	t.Cleanup(func() {
		c, err := amqp.Dial(brokerURL)
		if err != nil {
			return
		}
		defer func() { _ = c.Close() }()
		if cc, err := c.Channel(); err == nil {
			for _, b := range EventBindings {
				_ = cc.ExchangeDelete(b.Exchange, false, false)
			}
		}
	})

	t.Run("declare", func(t *testing.T) {
		declareEventExchanges(t)
		// The exchanges are now durable: re-declaring one non-durable is refused.
		probe, err := dialFanout(t).Channel()
		if err != nil {
			t.Fatal(err)
		}
		err = probe.ExchangeDeclare(EventBindings[0].Exchange, "topic", false, false, false, false, nil)
		if err == nil || !strings.Contains(err.Error(), "PRECONDITION_FAILED") {
			t.Fatalf("expected the exchange to be durable now, declare non-durable err = %v", err)
		}
	})
}

func queueExists(t *testing.T, name string) bool {
	t.Helper()
	ch, err := dialFanout(t).Channel() // a failed passive declare closes the channel, so one per probe
	if err != nil {
		t.Fatal(err)
	}
	_, err = ch.QueueDeclarePassive(name, false, true, true, false, nil)
	return err == nil || !strings.Contains(err.Error(), "NOT_FOUND")
}

func TestNewFanoutConsumer_ClosedConnection(t *testing.T) {
	conn := dialFanout(t)
	_ = conn.Close()
	if _, err := NewFanoutConsumer(conn, EventBindings, false, 0, nil); err == nil {
		t.Fatal("expected an error opening a channel on a closed connection")
	}
}

// Two consumers each get their own queue and each receives every event; the
// domain exchanges deliver only their narrow keys; events outside every binding
// reach nobody.
func TestFanoutConsumer_EveryInstanceReceivesEveryEvent(t *testing.T) {
	declareEventExchanges(t)
	type recv struct{ body string }
	start := func() (*FanoutConsumer, chan recv) {
		c, err := NewFanoutConsumer(dialFanout(t), EventBindings, false, time.Second, nil)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		out := make(chan recv, 16)
		err = c.Subscribe("evt.#", func(ctx context.Context, p []byte) error {
			out <- recv{body: string(p)}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return c, out
	}
	c1, out1 := start()
	c2, out2 := start()
	if c1.Queue() == c2.Queue() || !strings.HasPrefix(c1.Queue(), "amq.gen-") {
		t.Fatalf("queues must be distinct and server-named: %q %q", c1.Queue(), c2.Queue())
	}
	publishEvent(t, "ex.domain.order", "evt.order.created", "ignored-1") // not bound
	publishEvent(t, "ex.domain.order", "evt.order.saga.status.changed", "saga")
	publishEvent(t, "ex.domain.market", "evt.qual.checked", "qual")
	publishEvent(t, "catalog_events", "evt.catalog.offering.changed", "catalog")
	for i, out := range []chan recv{out1, out2} {
		for _, want := range []string{"saga", "qual", "catalog"} {
			select {
			case got := <-out:
				if got.body != want {
					t.Fatalf("instance %d got %q, want %q", i+1, got.body, want)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("instance %d never received %q", i+1, want)
			}
		}
		select {
		case got := <-out:
			t.Fatalf("instance %d received an unbound event: %q", i+1, got.body)
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// Reconnect behaviour: the queue is exclusive and auto-delete, so it disappears
// with its connection; events published while the replica is away are not queued
// for it and are lost, and the next consumer starts from a fresh queue.
func TestFanoutConsumer_QueueDisappearsWithConnectionAndGapEventsAreLost(t *testing.T) {
	declareEventExchanges(t)
	conn1 := dialFanout(t)
	c1, err := NewFanoutConsumer(conn1, EventBindings, false, time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c1.Subscribe("evt.#", func(context.Context, []byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if !queueExists(t, c1.Queue()) {
		t.Fatal("the queue must exist while the consumer is connected")
	}
	_ = conn1.Close() // the replica drops off the broker
	deadline := time.Now().Add(10 * time.Second)
	for queueExists(t, c1.Queue()) {
		if time.Now().After(deadline) {
			t.Fatal("the exclusive queue must be deleted with its connection")
		}
		time.Sleep(50 * time.Millisecond)
	}

	publishEvent(t, "catalog_events", "evt.catalog.gap", "gap") // published while nobody is subscribed: lost
	c2, err := NewFanoutConsumer(dialFanout(t), EventBindings, false, time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c2.Close() })
	if c2.Queue() == c1.Queue() {
		t.Fatal("a reconnecting replica gets a new queue")
	}
	out := make(chan string, 4)
	if err := c2.Subscribe("evt.#", func(_ context.Context, p []byte) error { out <- string(p); return nil }); err != nil {
		t.Fatal(err)
	}
	publishEvent(t, "catalog_events", "evt.catalog.after", "after")
	select {
	case got := <-out:
		if got != "after" {
			t.Fatalf("got %q: the event published during the gap must be lost", got)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("no event after reconnect")
	}
}

// Without RABBITMQ_PASSIVE_DECLARE-style passive declares, a missing exchange is
// created; with them it is an error.
func TestFanoutConsumer_PassiveRequiresProvisionedExchanges(t *testing.T) {
	conn := dialFanout(t)
	_, err := NewFanoutConsumer(conn, []EventBinding{{Exchange: "no.such.exchange", Key: "#"}}, true, 0, nil)
	if err == nil || !strings.Contains(err.Error(), "no.such.exchange") {
		t.Fatalf("err = %v", err)
	}
	declareEventExchanges(t)
	c, err := NewFanoutConsumer(dialFanout(t), EventBindings, true, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Close()
}
