package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"

	pkgrmq "tmf/pkg/rabbitmq"
)

// fakeFanoutChannel records the calls and lets a test fail any step.
type fakeFanoutChannel struct {
	mu          sync.Mutex
	exchanges   []string
	passiveSeen bool
	declared    []string // queue declare args as "name/durable/autoDelete/exclusive"
	binds       []EventBinding
	autoAck     bool

	exchangeErr, queueErr, bindErr, consumeErr, closeErr error

	msgs    chan amqp.Delivery
	closeCh chan *amqp.Error
	closes  int
}

func newFakeFanoutChannel() *fakeFanoutChannel {
	return &fakeFanoutChannel{msgs: make(chan amqp.Delivery, 8)}
}

func (f *fakeFanoutChannel) ExchangeDeclare(name, kind string, durable, _, _, _ bool, _ amqp.Table) error {
	f.exchanges = append(f.exchanges, name+"/"+kind)
	return f.exchangeErr
}

func (f *fakeFanoutChannel) ExchangeDeclarePassive(name, kind string, durable, _, _, _ bool, _ amqp.Table) error {
	f.passiveSeen = true
	f.exchanges = append(f.exchanges, name+"/"+kind)
	return f.exchangeErr
}

func (f *fakeFanoutChannel) QueueDeclare(name string, durable, autoDelete, exclusive, _ bool, _ amqp.Table) (amqp.Queue, error) {
	f.declared = append(f.declared, strings.Join([]string{name, b(durable), b(autoDelete), b(exclusive)}, "/"))
	return amqp.Queue{Name: "amq.gen-x"}, f.queueErr
}

func b(v bool) string {
	if v {
		return "t"
	}
	return "f"
}

func (f *fakeFanoutChannel) QueueBind(_, key, exchange string, _ bool, _ amqp.Table) error {
	f.binds = append(f.binds, EventBinding{Exchange: exchange, Key: key})
	return f.bindErr
}

func (f *fakeFanoutChannel) Consume(_, _ string, autoAck, _, _, _ bool, _ amqp.Table) (<-chan amqp.Delivery, error) {
	f.autoAck = autoAck
	return f.msgs, f.consumeErr
}

func (f *fakeFanoutChannel) NotifyClose(c chan *amqp.Error) chan *amqp.Error {
	f.closeCh = c
	return c
}

func (f *fakeFanoutChannel) Close() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closes++
	return f.closeErr
}

func TestFanoutConsumer_DeclaresExclusiveAutoDeleteServerNamedQueue(t *testing.T) {
	ch := newFakeFanoutChannel()
	c, err := newFanoutConsumer(ch, EventBindings, false, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(ch.declared, ","); got != "/f/t/t" { // server-named, not durable, auto-delete, exclusive
		t.Errorf("queue declare = %q", got)
	}
	if c.Queue() != "amq.gen-x" {
		t.Errorf("Queue() = %q", c.Queue())
	}
	if len(ch.exchanges) != len(EventBindings) || ch.passiveSeen {
		t.Errorf("exchanges = %v passive %v", ch.exchanges, ch.passiveSeen)
	}
}

func TestFanoutConsumer_PassiveDeclaresExchangesOnly(t *testing.T) {
	ch := newFakeFanoutChannel()
	if _, err := newFanoutConsumer(ch, EventBindings, true, 0, nil); err != nil {
		t.Fatal(err)
	}
	if !ch.passiveSeen {
		t.Error("passive mode must declare the exchanges passively")
	}
}

func TestFanoutConsumer_DeclareFailuresReleaseTheChannel(t *testing.T) {
	boom := errors.New("boom")
	for name, set := range map[string]func(*fakeFanoutChannel){
		"exchange": func(f *fakeFanoutChannel) { f.exchangeErr = boom },
		"queue":    func(f *fakeFanoutChannel) { f.queueErr = boom },
	} {
		t.Run(name, func(t *testing.T) {
			ch := newFakeFanoutChannel()
			set(ch)
			_, err := newFanoutConsumer(ch, EventBindings, false, 0, nil)
			if !errors.Is(err, boom) || ch.closes != 1 {
				t.Fatalf("err = %v, closes = %d", err, ch.closes)
			}
		})
	}
}

func TestFanoutConsumer_SubscribeBindsEveryExchangeAndAutoAcks(t *testing.T) {
	ch := newFakeFanoutChannel()
	c, _ := newFanoutConsumer(ch, EventBindings, false, 0, nil)
	defer func() { _ = c.Close() }()
	if err := c.Subscribe("evt.#", func(context.Context, []byte) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(ch.binds) != len(EventBindings) {
		t.Fatalf("binds = %v", ch.binds)
	}
	for i, want := range EventBindings {
		if ch.binds[i] != want {
			t.Errorf("bind %d = %v, want %v", i, ch.binds[i], want)
		}
	}
	if !ch.autoAck {
		t.Error("the fan-out queue must be consumed with auto-ack")
	}
	if err := c.Subscribe("evt.#", nil); err == nil {
		t.Error("a second Subscribe must fail")
	}
}

func TestFanoutConsumer_SubscribeFailures(t *testing.T) {
	boom := errors.New("boom")
	for name, set := range map[string]func(*fakeFanoutChannel){
		"bind":    func(f *fakeFanoutChannel) { f.bindErr = boom },
		"consume": func(f *fakeFanoutChannel) { f.consumeErr = boom },
	} {
		t.Run(name, func(t *testing.T) {
			ch := newFakeFanoutChannel()
			c, _ := newFanoutConsumer(ch, EventBindings, false, 0, nil)
			set(ch)
			if err := c.Subscribe("evt.#", nil); !errors.Is(err, boom) {
				t.Fatalf("Subscribe = %v", err)
			}
		})
	}
}

func TestFanoutConsumer_DeliversWithHubContext(t *testing.T) {
	ch := newFakeFanoutChannel()
	c, _ := newFanoutConsumer(ch, EventBindings, false, time.Second, nil)
	defer func() { _ = c.Close() }()
	type got struct {
		body                string
		user, corr, routing any
		deadline            bool
	}
	out := make(chan got, 2)
	err := c.Subscribe("evt.#", func(ctx context.Context, p []byte) error {
		_, dl := ctx.Deadline()
		out <- got{string(p), ctx.Value(pkgrmq.ContextKeyUserID), ctx.Value(pkgrmq.ContextKeyCorrelationID), ctx.Value(pkgrmq.ContextKeyRoutingKey), dl}
		if string(p) == "fail" {
			return errors.New("handler failed") // dropped, the loop goes on
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	ch.msgs <- amqp.Delivery{RoutingKey: "evt.qual.checked", Body: []byte("fail"),
		Headers: amqp.Table{pkgrmq.HeaderUserID: "u1", pkgrmq.HeaderCorrelationID: "c1"}}
	ch.msgs <- amqp.Delivery{RoutingKey: "evt.x", Body: []byte("ok"), Headers: amqp.Table{pkgrmq.HeaderUserID: 7}}
	first, second := <-out, <-out
	if first.body != "fail" || first.user != "u1" || first.corr != "c1" || first.routing != "evt.qual.checked" || !first.deadline {
		t.Errorf("first = %+v", first)
	}
	if second.body != "ok" || second.user != nil || second.corr != nil {
		t.Errorf("second = %+v", second)
	}
}

func TestFanoutConsumer_NoTimeoutMeansNoDeadline(t *testing.T) {
	ch := newFakeFanoutChannel()
	c, _ := newFanoutConsumer(ch, EventBindings, false, 0, nil)
	defer func() { _ = c.Close() }()
	out := make(chan bool, 1)
	_ = c.Subscribe("evt.#", func(ctx context.Context, _ []byte) error {
		_, dl := ctx.Deadline()
		out <- dl
		return nil
	})
	ch.msgs <- amqp.Delivery{}
	if <-out {
		t.Error("a zero timeout must not set a deadline")
	}
}

func TestFanoutConsumer_CloseIsIdempotentAndQuiet(t *testing.T) {
	ch := newFakeFanoutChannel()
	lost := make(chan error, 1)
	c, _ := newFanoutConsumer(ch, EventBindings, false, 0, func(err error) { lost <- err })
	_ = c.Subscribe("evt.#", func(context.Context, []byte) error { return nil })
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	if err := c.Close(); err != nil || ch.closes != 1 {
		t.Fatalf("second Close = %v, closes = %d", err, ch.closes)
	}
	close(ch.msgs) // the delivery channel ends after Close: not a loss
	select {
	case err := <-lost:
		t.Fatalf("Close reported a loss: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestFanoutConsumer_CloseErrors(t *testing.T) {
	ch := newFakeFanoutChannel()
	ch.closeErr = amqp.ErrClosed
	c, _ := newFanoutConsumer(ch, EventBindings, false, 0, nil)
	if err := c.Close(); err != nil {
		t.Errorf("an already closed channel is fine: %v", err)
	}
	ch2 := newFakeFanoutChannel()
	ch2.closeErr = errors.New("boom")
	c2, _ := newFanoutConsumer(ch2, EventBindings, false, 0, nil)
	if err := c2.Close(); err == nil {
		t.Error("expected the close error")
	}
}

func TestFanoutConsumer_BrokerDropReportsLossWithReason(t *testing.T) {
	old := closeReasonWait
	closeReasonWait = time.Second
	t.Cleanup(func() { closeReasonWait = old })
	ch := newFakeFanoutChannel()
	lost := make(chan error, 1)
	c, _ := newFanoutConsumer(ch, EventBindings, false, 0, func(err error) { lost <- err })
	_ = c.Subscribe("evt.#", func(context.Context, []byte) error { return nil })
	ch.closeCh <- &amqp.Error{Code: 406, Reason: "PRECONDITION_FAILED"}
	close(ch.msgs)
	err := <-lost
	if err == nil || !strings.Contains(err.Error(), "PRECONDITION_FAILED") {
		t.Fatalf("loss = %v", err)
	}
}

func TestFanoutConsumer_BrokerDropWithoutReason(t *testing.T) {
	old := closeReasonWait
	closeReasonWait = 20 * time.Millisecond
	t.Cleanup(func() { closeReasonWait = old })
	ch := newFakeFanoutChannel()
	lost := make(chan error, 1)
	c, _ := newFanoutConsumer(ch, EventBindings, false, 0, func(err error) { lost <- err })
	_ = c.Subscribe("evt.#", func(context.Context, []byte) error { return nil })
	close(ch.msgs)
	if err := <-lost; err == nil || !strings.Contains(err.Error(), "delivery channel closed") {
		t.Fatalf("loss = %v", err)
	}
	// A nil reason (notify channel closed) also reads as a plain loss.
	ch2 := newFakeFanoutChannel()
	lost2 := make(chan error, 1)
	c2, _ := newFanoutConsumer(ch2, EventBindings, false, 0, func(err error) { lost2 <- err })
	_ = c2.Subscribe("evt.#", func(context.Context, []byte) error { return nil })
	close(ch2.closeCh)
	close(ch2.msgs)
	if err := <-lost2; err == nil || strings.Contains(err.Error(), "broker closed") {
		t.Fatalf("loss = %v", err)
	}
}

func TestFanoutConsumer_DropWithoutCallbackIsFine(t *testing.T) {
	old := closeReasonWait
	closeReasonWait = time.Millisecond
	t.Cleanup(func() { closeReasonWait = old })
	ch := newFakeFanoutChannel()
	c, _ := newFanoutConsumer(ch, EventBindings, false, 0, nil)
	_ = c.Subscribe("evt.#", func(context.Context, []byte) error { return nil })
	close(ch.msgs)
	<-c.done // the loop ended without a callback to call
}

// A delivery channel that ends after Close is not a loss, even if the loop sees
// the closed channel before the stop signal.
func TestFanoutConsumer_LostIsQuietAfterClose(t *testing.T) {
	ch := newFakeFanoutChannel()
	called := false
	c, _ := newFanoutConsumer(ch, EventBindings, false, 0, func(error) { called = true })
	_ = c.Close()
	c.lost()
	if called {
		t.Error("lost() after Close must not report")
	}
}

// The BFF binds exactly what scripts/rabbitmq/definitions.json binds to the shared
// queue q.bff.events, so both modes deliver the same events.
func TestEventBindings_MatchSharedQueueDefinitions(t *testing.T) {
	raw, err := os.ReadFile("../../../../../../scripts/rabbitmq/definitions.json")
	if err != nil {
		t.Fatal(err)
	}
	var defs struct {
		Bindings []struct {
			Source, Destination string
			DestinationType     string `json:"destination_type"`
			Key                 string `json:"routing_key"`
		} `json:"bindings"`
	}
	if err := json.Unmarshal(raw, &defs); err != nil {
		t.Fatal(err)
	}
	want := map[EventBinding]bool{}
	for _, b := range EventBindings {
		want[b] = true
	}
	for _, d := range defs.Bindings {
		if d.Destination != "q.bff.events" || d.DestinationType != "queue" {
			continue
		}
		bd := EventBinding{Exchange: d.Source, Key: d.Key}
		if !want[bd] {
			t.Errorf("definitions.json binds q.bff.events to %v, EventBindings lacks it", bd)
		}
		delete(want, bd)
	}
	if len(want) != 0 {
		t.Errorf("EventBindings not in definitions.json: %v", want)
	}
}
