package rabbitmq

import (
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

// With no debug client connected, the broadcast path does no work at all: the
// broadcaster records zero calls (and builds no message, no JSON).
func TestClient_NoDebugClient_NoBroadcastWork(t *testing.T) {
	b := &mockBroadcaster{idle: true}
	c := &Client{broadcaster: b}
	if c.debugActive() {
		t.Fatal("debugActive = true with an idle broadcaster")
	}
	// CallRPC/PublishCommand gate on debugActive; the gate itself must not
	// allocate (the whole point of the check).
	if allocs := testing.AllocsPerRun(100, func() { _ = c.debugActive() }); allocs != 0 {
		t.Errorf("debugActive allocs = %v, want 0", allocs)
	}
	if b.calls != 0 {
		t.Errorf("Broadcast called %d times with no debug client", b.calls)
	}
	if (&Client{}).debugActive() {
		t.Error("debugActive = true without a broadcaster")
	}
}

func TestClient_PublishCommand_NoDebugClient_NoBroadcast(t *testing.T) {
	b := &mockBroadcaster{idle: true}
	c := &Client{broadcaster: b}
	// The shared RPC client is nil: the publish panics after the gate, proving
	// the broadcast was skipped (calls stays 0) and not attempted.
	func() {
		defer func() { _ = recover() }()
		_ = c.PublishCommand(t.Context(), "ex", "rk", map[string]string{"a": "b"})
	}()
	if b.calls != 0 {
		t.Errorf("Broadcast called %d times with no debug client", b.calls)
	}
}

func TestClient_PublishCommand_DebugClient_Broadcasts(t *testing.T) {
	b := &mockBroadcaster{}
	c := &Client{broadcaster: b}
	func() {
		defer func() { _ = recover() }()
		_ = c.PublishCommand(t.Context(), "ex", "rk", map[string]string{"a": "b"})
	}()
	if b.calls != 1 || b.lastMsg.Type != "request" {
		t.Errorf("calls=%d msg=%+v, want one request broadcast", b.calls, b.lastMsg)
	}
}

// A connected debug client gets the same message shape as before: the payload
// and reply are embedded verbatim as JSON objects (no decode and re-encode).
func TestDebugMessage_PayloadIsEmbeddedRaw(t *testing.T) {
	b := &mockBroadcaster{}
	c := &Client{broadcaster: b}
	c.broadcastRequest("ex", "rk", map[string]any{"b": 1, "a": []int{1, 2}}, map[string]any{"h": "v"})
	out, err := json.Marshal(b.lastMsg)
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	pl, ok := got["payload"].(map[string]any)
	if !ok || pl["b"] != float64(1) || len(pl["a"].([]any)) != 2 {
		t.Errorf("request payload = %v", got["payload"])
	}
	if got["type"] != "request" || got["topic"] != "rk" || got["exchange"] != "ex" || got["service"] != "bff" {
		t.Errorf("request envelope = %v", got)
	}

	reply := []byte(`{"z": 1, "a": {"n": null}}`)
	c.broadcastReply("rk", reply)
	if string(b.lastMsg.Payload) != string(reply) {
		t.Errorf("reply payload = %s, want the reply bytes verbatim", b.lastMsg.Payload)
	}
	out, _ = json.Marshal(b.lastMsg)
	if err := json.Unmarshal(out, &got); err != nil || got["type"] != "reply" || got["topic"] != "rpc.reply" {
		t.Errorf("reply envelope = %s (%v)", out, err)
	}
}

func TestRequestPayload(t *testing.T) {
	cases := []struct {
		name string
		in   any
		want string
	}{
		{"object", map[string]string{"k": "v"}, `{"k":"v"}`},
		{"struct", struct{ A int }{1}, `{"A":1}`},
		{"string", "hi", `{"data":"hi"}`},
		{"array", []int{1}, `{"data":[1]}`},
		{"nil", nil, `{"data":null}`},
		{"unencodable", make(chan int), `{"data":null}`},
	}
	for _, tc := range cases {
		if got := string(requestPayload(tc.in)); got != tc.want {
			t.Errorf("%s: requestPayload = %s, want %s", tc.name, got, tc.want)
		}
	}
}

func TestObjectPayload(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"object", `{"a":1}`, `{"a":1}`},
		{"leading space", " \n{\"a\":1}", " \n{\"a\":1}"},
		{"array", `[1]`, `{"raw":"[1]"}`},
		{"scalar", `7`, `{"raw":"7"}`},
		{"truncated object", `{"a":`, `{"raw":"{\"a\":"}`},
		{"empty", ``, `{"raw":""}`},
		{"text", `invalid-json`, `{"raw":"invalid-json"}`},
	}
	for _, tc := range cases {
		if got := string(objectPayload([]byte(tc.in))); got != tc.want {
			t.Errorf("%s: objectPayload = %s, want %s", tc.name, got, tc.want)
		}
	}
}

// An idle broadcaster makes the debug consumer drop deliveries without
// producing messages.
func TestDebugConsumer_HandleMessages_IdleBroadcasterSkips(t *testing.T) {
	b := newRecordingBroadcaster()
	b.idle = true
	dc := &DebugConsumer{broadcaster: b}
	msgs := make(chan amqp.Delivery, 1)
	closed := make(chan *amqp.Error, 1)
	closed <- nil
	done := make(chan error, 1)
	go func() { done <- dc.handleMessages(nil, msgs, closed) }()
	msgs <- amqp.Delivery{RoutingKey: "evt.x.y", Exchange: "tmf.x", Body: []byte(`{}`)}
	close(msgs) // handled in order: the loop saw the delivery before the close
	if err := <-done; err == nil {
		t.Error("handleMessages returned nil after the delivery channel closed")
	}
	if n := len(b.snapshot()); n != 0 {
		t.Errorf("idle broadcaster received %d messages", n)
	}
}

// ---- DebugSubscriber ----

type subFake struct {
	mu       sync.Mutex
	starts   int
	startErr error
	chans    []*fakeChannel
}

func (f *subFake) newConsumer() *DebugConsumer {
	fc := &fakeChannel{deliveries: make(chan amqp.Delivery)}
	f.mu.Lock()
	f.chans = append(f.chans, fc)
	f.mu.Unlock()
	return &DebugConsumer{broadcaster: newRecordingBroadcaster(), openChannel: func() (debugChannel, error) { return fc, nil }}
}

func (f *subFake) start(dc *DebugConsumer, exchange string) error {
	f.mu.Lock()
	f.starts++
	err := f.startErr
	f.mu.Unlock()
	if err != nil {
		return err
	}
	return dc.StartSubscribing(exchange)
}

func newTestSubscriber(f *subFake, active *bool) *DebugSubscriber {
	return &DebugSubscriber{
		active:      func() bool { return *active },
		exchange:    "tmf.events",
		newConsumer: f.newConsumer,
		start:       f.start,
		lost:        make(chan error, 1),
	}
}

func TestDebugSubscriber_StartsAndStopsWithClients(t *testing.T) {
	f := &subFake{}
	active := false
	s := newTestSubscriber(f, &active)

	s.Reconcile() // no client: nothing runs
	if f.starts != 0 {
		t.Fatalf("started with no client")
	}

	active = true
	s.Reconcile()
	s.Reconcile() // idempotent
	if f.starts != 1 {
		t.Fatalf("starts = %d, want 1", f.starts)
	}

	active = false
	s.Reconcile()
	waitCloses(t, f.chans[0], 1)
	s.Reconcile() // idempotent

	active = true // a client returns: a fresh consumer, a fresh channel
	s.Reconcile()
	if f.starts != 2 || len(f.chans) != 2 {
		t.Fatalf("starts=%d chans=%d, want 2 and 2", f.starts, len(f.chans))
	}
	s.Stop()
	waitCloses(t, f.chans[1], 1)
	s.Reconcile() // stopped for good
	if f.starts != 2 {
		t.Errorf("Reconcile after Stop started a consumer")
	}
	s.Stop() // idempotent
}

func TestDebugSubscriber_StartFailureIsRetriedOnNextReconcile(t *testing.T) {
	f := &subFake{startErr: errors.New("channel down")}
	active := true
	s := newTestSubscriber(f, &active)
	s.Reconcile()
	if s.cur != nil {
		t.Fatal("a failed start left a consumer")
	}
	f.mu.Lock()
	f.startErr = nil
	f.mu.Unlock()
	s.Reconcile()
	if s.cur == nil || f.starts != 2 {
		t.Fatalf("retry did not start: cur=%v starts=%d", s.cur, f.starts)
	}
	s.Stop()
}

func TestDebugSubscriber_ForwardsBrokerLoss(t *testing.T) {
	f := &subFake{}
	active := true
	s := newTestSubscriber(f, &active)
	s.Reconcile()
	f.chans[0].notify <- &amqp.Error{Code: amqp.ConnectionForced, Reason: "forced"}
	close(f.chans[0].deliveries)
	select {
	case err := <-s.Lost():
		if err == nil {
			t.Fatal("nil loss")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("broker loss not forwarded")
	}
	s.Stop()
}

func TestDebugSubscriber_SecondLossIsNotBlocking(t *testing.T) {
	s := &DebugSubscriber{lost: make(chan error, 1)}
	s.lost <- errors.New("first")
	dc := &DebugConsumer{}
	dc.lostLocked() <- errors.New("second")
	s.forwardLost(dc, nil) // full lost channel: dropped, must not block
}

func TestNewDebugSubscriber(t *testing.T) {
	called := 0
	s := NewDebugSubscriber(nil, newRecordingBroadcaster(), func() bool { return true }, func(*DebugConsumer, string) error { called++; return errors.New("x") }, "tmf.events")
	if s.Lost() == nil || s.newConsumer() == nil {
		t.Fatal("NewDebugSubscriber did not wire a consumer factory")
	}
	s.Reconcile()
	if called != 1 {
		t.Errorf("start called %d times", called)
	}
}
