package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pkgrmq "tmf/pkg/rabbitmq"

	amqp "github.com/rabbitmq/amqp091-go"
)

// recordingBroadcaster is a goroutine-safe Broadcaster.
type recordingBroadcaster struct {
	mu   sync.Mutex
	msgs []DebugMessage
	ch   chan DebugMessage
	idle bool // Active reports false (no debug client connected)
}

func (r *recordingBroadcaster) Active() bool { return !r.idle }

func newRecordingBroadcaster() *recordingBroadcaster {
	return &recordingBroadcaster{ch: make(chan DebugMessage, 32)}
}

func (r *recordingBroadcaster) Broadcast(msg any) {
	d, ok := msg.(DebugMessage)
	if !ok {
		return
	}
	r.mu.Lock()
	r.msgs = append(r.msgs, d)
	r.mu.Unlock()
	r.ch <- d
}

func (r *recordingBroadcaster) snapshot() []DebugMessage {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]DebugMessage(nil), r.msgs...)
}

func newTestClient(t *testing.T) *Client {
	t.Helper()
	c, err := NewClient(brokerURL)
	if err != nil {
		t.Fatalf("NewClient: %v", err)
	}
	t.Cleanup(c.Close)
	return c
}

// startEchoServer declares exchange and answers every message on routingKey
// with {"echo": <request body>}.
func startEchoServer(t *testing.T, c *Client, exchange, routingKey string) {
	t.Helper()
	ch, err := c.Connection().Channel()
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	if err := ch.ExchangeDeclare(exchange, "topic", false, true, false, false, nil); err != nil {
		t.Fatalf("exchange: %v", err)
	}
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatalf("queue: %v", err)
	}
	if err := ch.QueueBind(q.Name, routingKey, exchange, false, nil); err != nil {
		t.Fatalf("bind: %v", err)
	}
	msgs, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	if err != nil {
		t.Fatalf("consume: %v", err)
	}
	go func() {
		for d := range msgs {
			reply, _ := json.Marshal(map[string]json.RawMessage{"echo": d.Body})
			_ = ch.Publish("", d.ReplyTo, false, false, amqp.Publishing{
				ContentType:   "application/json",
				CorrelationId: d.CorrelationId,
				Body:          reply,
			})
		}
	}()
}

func TestNewClient_DefaultURLAndFailure(t *testing.T) {
	orig := newRPCClientFunc
	t.Cleanup(func() { newRPCClientFunc = orig })

	var gotURL string
	boom := errors.New("dial refused")
	newRPCClientFunc = func(url string, _ ...pkgrmq.RPCClientOption) (*pkgrmq.RPCClient, error) {
		gotURL = url
		return nil, boom
	}

	c, err := NewClient("")
	if c != nil || !errors.Is(err, boom) {
		t.Fatalf("NewClient = %v, %v; want nil and the constructor error", c, err)
	}
	if gotURL != "amqp://guest:guest@localhost:5672/" {
		t.Errorf("empty URL should default to the local broker, got %q", gotURL)
	}
}

func TestClient_CallRPC_BroadcastsRequestAndReply(t *testing.T) {
	c := newTestClient(t)
	startEchoServer(t, c, "test.bff.rpc", "echo.key")
	b := newRecordingBroadcaster()
	c.SetBroadcaster(b)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.CallRPC(ctx, "test.bff.rpc", "echo.key", map[string]string{"a": "b"}, map[string]any{"h": "v"})
	if err != nil {
		t.Fatalf("CallRPC: %v", err)
	}
	if string(resp) != `{"echo":{"a":"b"}}` {
		t.Errorf("reply = %s", resp)
	}

	msgs := b.snapshot()
	if len(msgs) != 2 || msgs[0].Type != "request" || msgs[1].Type != "reply" {
		t.Fatalf("broadcasts = %+v, want a request then a reply", msgs)
	}
	if msgs[0].Topic != "echo.key" || msgs[0].Exchange != "test.bff.rpc" || msgs[0].Headers["h"] != "v" {
		t.Errorf("request broadcast = %+v", msgs[0])
	}
}

func TestClient_CallRPC_WithoutBroadcaster(t *testing.T) {
	c := newTestClient(t)
	startEchoServer(t, c, "test.bff.rpc2", "echo.key")

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	resp, err := c.CallRPC(ctx, "test.bff.rpc2", "echo.key", map[string]string{"x": "y"}, nil)
	if err != nil || string(resp) != `{"echo":{"x":"y"}}` {
		t.Fatalf("CallRPC = %s, %v", resp, err)
	}
}

func TestClient_CallRPC_ErrorSkipsReplyBroadcast(t *testing.T) {
	c := newTestClient(t)
	b := newRecordingBroadcaster()
	c.SetBroadcaster(b)

	// Nobody answers: the call times out and only the request is broadcast.
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.CallRPC(ctx, "test.bff.nobody", "none", map[string]string{}, nil); err == nil {
		t.Fatal("expected a timeout error")
	}
	msgs := b.snapshot()
	if len(msgs) != 1 || msgs[0].Type != "request" {
		t.Errorf("broadcasts = %+v, want only the request", msgs)
	}
}

func TestClient_PublishCommand_Broadcasts(t *testing.T) {
	c := newTestClient(t)
	b := newRecordingBroadcaster()
	c.SetBroadcaster(b)

	// Publishing needs no consumer; the message is simply unroutable.
	if err := c.PublishCommand(context.Background(), "", "no.such.queue", map[string]string{"k": "v"}); err != nil {
		t.Fatalf("PublishCommand: %v", err)
	}
	msgs := b.snapshot()
	if len(msgs) != 1 || msgs[0].Type != "request" || msgs[0].Topic != "no.such.queue" {
		t.Errorf("broadcasts = %+v", msgs)
	}

	// Without a broadcaster the publish still succeeds.
	c2 := newTestClient(t)
	if err := c2.PublishCommand(context.Background(), "", "no.such.queue", map[string]string{}); err != nil {
		t.Fatalf("PublishCommand without broadcaster: %v", err)
	}
}

func TestClient_Close_NilRPCClient(t *testing.T) {
	(&Client{}).Close() // must not panic
}

// declareDebugExchanges creates the exchanges StartSubscribing binds to. They are
// non-durable, so they are deleted when the test ends: the broker is shared with the
// fanout tests, which declare the same exchanges durable (PRECONDITION_FAILED otherwise).
func declareDebugExchanges(t *testing.T, c *Client) *amqp.Channel {
	t.Helper()
	ch, err := c.Connection().Channel()
	if err != nil {
		t.Fatalf("channel: %v", err)
	}
	t.Cleanup(func() { _ = ch.Close() })
	for _, ex := range debugExchanges {
		if err := ch.ExchangeDeclare(ex, "topic", false, false, false, false, nil); err != nil {
			t.Fatalf("declare %s: %v", ex, err)
		}
	}
	t.Cleanup(func() { // runs before the channel is closed
		for _, ex := range debugExchanges {
			_ = ch.ExchangeDelete(ex, false, false)
		}
	})
	return ch
}

func TestDebugConsumer_StartSubscribing_ForwardsBrokerMessages(t *testing.T) {
	c := newTestClient(t)
	ch := declareDebugExchanges(t, c)
	b := newRecordingBroadcaster()

	dc := NewDebugConsumer(c, b)
	if err := dc.StartSubscribing("ignored"); err != nil {
		t.Fatalf("StartSubscribing: %v", err)
	}

	if err := ch.Publish("tmf.customer", "evt.customer.created", false, false, amqp.Publishing{
		CorrelationId: "corr-9",
		Body:          []byte(`{"id":"c1"}`),
	}); err != nil {
		t.Fatalf("publish: %v", err)
	}

	select {
	case m := <-b.ch:
		if m.Type != "event" || m.Topic != "evt.customer.created" || m.Service != "customer" ||
			m.CorrelationID != "corr-9" || string(m.Payload) != `{"id":"c1"}` {
			t.Errorf("debug message = %+v", m)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("debug consumer never forwarded the message")
	}
}

func TestDebugConsumer_StartSubscribing_ChannelError(t *testing.T) {
	c, err := NewClient(brokerURL)
	if err != nil {
		t.Fatal(err)
	}
	c.Close() // closed connection: opening a channel fails

	dc := NewDebugConsumer(c, newRecordingBroadcaster())
	if err := dc.StartSubscribing("x"); err == nil {
		t.Fatal("expected a channel error")
	}
}

func TestDebugConsumer_StartSubscribing_BindErrorWhenExchangeMissing(t *testing.T) {
	c := newTestClient(t)
	// Make sure the first exchange is absent (the previous tests' exchanges are
	// non-durable but may still exist on the shared broker).
	ch, err := c.Connection().Channel()
	if err != nil {
		t.Fatal(err)
	}
	_ = ch.ExchangeDelete(debugExchanges[0], false, false)
	_ = ch.Close()

	dc := NewDebugConsumer(c, newRecordingBroadcaster())
	err = dc.StartSubscribing("x")
	if err == nil {
		t.Fatal("expected a bind error for a missing exchange")
	}
}

// fakeChannel scripts the failures of each AMQP step.
type fakeChannel struct {
	declareErr, bindErr, consumeErr error
	deliveries                      chan amqp.Delivery
	bound                           []string
	closes                          atomic.Int32
	notify                          chan *amqp.Error
}

func (f *fakeChannel) NotifyClose(c chan *amqp.Error) chan *amqp.Error {
	f.notify = c
	return c
}

func (f *fakeChannel) Close() error {
	f.closes.Add(1)
	return nil
}

func (f *fakeChannel) QueueDeclare(string, bool, bool, bool, bool, amqp.Table) (amqp.Queue, error) {
	return amqp.Queue{Name: "q"}, f.declareErr
}

func (f *fakeChannel) QueueBind(_, _, exchange string, _ bool, _ amqp.Table) error {
	f.bound = append(f.bound, exchange)
	return f.bindErr
}

func (f *fakeChannel) Consume(string, string, bool, bool, bool, bool, amqp.Table) (<-chan amqp.Delivery, error) {
	return f.deliveries, f.consumeErr
}

func TestDebugConsumer_StartSubscribing_StepFailures(t *testing.T) {
	cases := []struct {
		name    string
		ch      *fakeChannel
		open    error
		wantMsg string
	}{
		{"OpenChannel", &fakeChannel{}, errors.New("no channel"), "failed updates channel"},
		{"Declare", &fakeChannel{declareErr: errors.New("x")}, nil, "failed declare debug queue"},
		{"Bind", &fakeChannel{bindErr: errors.New("x")}, nil, "failed to bind debug queue to tmf.party"},
		{"Consume", &fakeChannel{consumeErr: errors.New("x")}, nil, "failed register debug consumer"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dc := &DebugConsumer{
				broadcaster: newRecordingBroadcaster(),
				openChannel: func() (debugChannel, error) {
					if tc.open != nil {
						return nil, tc.open
					}
					return tc.ch, nil
				},
			}
			err := dc.StartSubscribing("x")
			if err == nil || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Errorf("err = %v, want it to contain %q", err, tc.wantMsg)
			}
		})
	}
}

func TestDebugConsumer_StartSubscribing_BindsEveryExchange(t *testing.T) {
	f := &fakeChannel{deliveries: make(chan amqp.Delivery)}
	close(f.deliveries)
	dc := &DebugConsumer{broadcaster: newRecordingBroadcaster(), openChannel: func() (debugChannel, error) { return f, nil }}
	if err := dc.StartSubscribing("x"); err != nil {
		t.Fatal(err)
	}
	if len(f.bound) != len(debugExchanges) {
		t.Errorf("bound %v, want %v", f.bound, debugExchanges)
	}
}
