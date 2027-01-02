package rabbitmq

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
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

// Many goroutines toggle the wanted state and Reconcile concurrently (run with
// -race): a consumer is only ever started while none is registered as running
// and no other start is in flight (so at most one consumer is running at any
// time; any number of detached ones may still be closing outside the mutex,
// depending on scheduling), and after the final Stop none is left (every
// channel opened was closed exactly once).
func TestDebugSubscriber_ConcurrentReconcile_StressNoLeak(t *testing.T) {
	var active atomic.Bool
	f := &subFake{}
	open := func() int {
		f.mu.Lock()
		defer f.mu.Unlock()
		n := 0
		for _, fc := range f.chans {
			if fc.closes.Load() == 0 {
				n++
			}
		}
		return n
	}
	var overlap, inFlight atomic.Int32
	var s *DebugSubscriber
	s = &DebugSubscriber{
		active:      active.Load,
		exchange:    "tmf.events",
		newConsumer: f.newConsumer,
		start: func(dc *DebugConsumer, ex string) error {
			// The invariant is read from the subscriber's own state, not from
			// the count of open channels: a detached consumer's close may lag
			// arbitrarily under load, and several can be closing at once.
			s.mu.Lock()
			running, starting := s.cur != nil, s.starting
			s.mu.Unlock()
			concurrent := inFlight.Add(1) != 1
			defer inFlight.Add(-1)
			if running || !starting || concurrent {
				overlap.Add(1)
				// Fail the start so a Reconcile that wrongly starts while a
				// consumer is current returns instead of looping forever and
				// hanging the test to the CI timeout.
				return errors.New("start overlapped a running consumer")
			}
			return f.start(dc, ex)
		},
		lost: make(chan error, 1),
	}
	var wg sync.WaitGroup
	for g := 0; g < 32; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				active.Store((g+i)%2 == 0)
				s.Reconcile()
			}
		}(g)
	}
	wg.Wait()
	s.Stop()

	if n := overlap.Load(); n != 0 {
		t.Errorf("%d starts overlapped a running consumer", n)
	}
	if n := open(); n != 0 {
		t.Errorf("%d consumer channel(s) still open after Stop", n)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.chans) == 0 {
		t.Fatal("no consumer was ever built")
	}
	for _, fc := range f.chans {
		if c := fc.closes.Load(); c != 1 {
			t.Errorf("channel closed %d times, want 1", c)
		}
	}
	if s.cur != nil || s.starting {
		t.Errorf("after Stop: cur=%v starting=%v", s.cur, s.starting)
	}
}

// A Reconcile never starts a second consumer while one is current. The start
// hook is bounded: a second start (a Reconcile that dropped its s.cur == nil
// check would loop forever) is failed, which ends the loop, so the regression
// is reported instead of hanging until the test timeout.
func TestDebugSubscriber_ReconcileDoesNotStartWhileRunning(t *testing.T) {
	f := &subFake{}
	active := true
	s := newTestSubscriber(f, &active)
	// Registered up front so the timeout t.Fatal path below also stops the
	// subscriber and its consumer.
	t.Cleanup(s.Stop)
	var starts atomic.Int32
	s.start = func(dc *DebugConsumer, ex string) error {
		if starts.Add(1) > 1 {
			return errors.New("second start while a consumer is current")
		}
		return f.start(dc, ex)
	}
	done := make(chan struct{})
	go func() { s.Reconcile(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Reconcile did not return: it keeps starting consumers while one is current")
	}
	if n := starts.Load(); n != 1 {
		t.Errorf("start called %d times, want 1 (a consumer was started while one was current)", n)
	}
}

// Stop must not wait for a slow broker start, and the consumer that start
// finally builds is stopped (not leaked) once it returns.
func TestDebugSubscriber_StopDoesNotWaitForSlowStart(t *testing.T) {
	f := &subFake{}
	active := true
	entered, release := make(chan struct{}), make(chan struct{})
	s := newTestSubscriber(f, &active)
	s.start = func(dc *DebugConsumer, ex string) error {
		close(entered)
		<-release
		return f.start(dc, ex)
	}
	done := make(chan struct{})
	go func() { s.Reconcile(); close(done) }()
	<-entered

	s.Reconcile() // a start is in flight: returns at once, starts nothing else
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop waited for the slow start")
	}
	close(release)
	<-done
	if len(f.chans) != 1 {
		t.Fatalf("chans = %d, want 1", len(f.chans))
	}
	waitCloses(t, f.chans[0], 1)
	if s.cur != nil {
		t.Error("consumer leaked after Stop during start")
	}
}

// A client leaving while a start is in flight stops the new consumer when the
// start returns.
func TestDebugSubscriber_ClientLeavesDuringStart(t *testing.T) {
	f := &subFake{}
	active := true
	entered, release := make(chan struct{}), make(chan struct{})
	s := newTestSubscriber(f, &active)
	s.start = func(dc *DebugConsumer, ex string) error {
		close(entered)
		<-release
		return f.start(dc, ex)
	}
	done := make(chan struct{})
	go func() { s.Reconcile(); close(done) }()
	<-entered
	s.mu.Lock()
	active = false
	s.mu.Unlock()
	close(release)
	<-done
	waitCloses(t, f.chans[0], 1)
	if s.cur != nil {
		t.Error("consumer kept although no client is connected")
	}
}

// slowCloseChannel is a fakeChannel whose Close blocks until released.
type slowCloseChannel struct {
	*fakeChannel
	entered chan struct{}
	release chan struct{}
}

func (c *slowCloseChannel) Close() error {
	close(c.entered)
	<-c.release
	return c.fakeChannel.Close()
}

// A client that registers while a start is in flight and then sees that start
// fail is not left without a consumer: the starter retries once.
func TestDebugSubscriber_RegistrationDuringFailingStart_IsRetried(t *testing.T) {
	f := &subFake{}
	active := true
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	s := newTestSubscriber(f, &active)
	s.start = func(dc *DebugConsumer, ex string) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
			return errors.New("broker blip")
		}
		return f.start(dc, ex)
	}
	done := make(chan struct{})
	go func() { s.Reconcile(); close(done) }()
	<-entered
	s.Reconcile() // a second client registers: skipped, remembered
	close(release)
	<-done
	if calls.Load() != 2 || s.cur == nil {
		t.Fatalf("calls=%d cur=%v, want the failed start retried once", calls.Load(), s.cur)
	}
	s.Stop()
}

// With the broker down the retry is bounded: one extra attempt per Reconcile
// call, never a loop.
func TestDebugSubscriber_FailingStartRetryIsBounded(t *testing.T) {
	active := true
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	s := newTestSubscriber(&subFake{}, &active)
	s.start = func(*DebugConsumer, string) error {
		if calls.Add(1) == 1 {
			close(entered)
			<-release
		}
		return errors.New("broker down")
	}
	done := make(chan struct{})
	go func() { s.Reconcile(); close(done) }()
	<-entered
	s.Reconcile()
	close(release)
	<-done
	if n := calls.Load(); n != 2 {
		t.Fatalf("start attempts = %d, want 2", n)
	}
	if s.cur != nil || s.starting {
		t.Errorf("cur=%v starting=%v after failed starts", s.cur, s.starting)
	}
}

// A panic in start is recovered: the subscriber is not wedged, the half-built
// consumer is stopped, and the next Reconcile starts normally.
func TestDebugSubscriber_PanickingStart_DoesNotWedge(t *testing.T) {
	f := &subFake{}
	active := true
	s := newTestSubscriber(f, &active)
	s.start = func(*DebugConsumer, string) error { panic("boom") }
	s.Reconcile() // must neither panic nor unlock an unlocked mutex
	if s.starting || s.cur != nil {
		t.Fatalf("starting=%v cur=%v after a panicking start", s.starting, s.cur)
	}
	s.start = f.start
	s.Reconcile()
	if s.cur == nil {
		t.Fatal("subscriber wedged after a panicking start")
	}
	s.Stop()
}

// A client that leaves and rejoins while the start is blocked leaves exactly
// one running consumer when the start returns.
func TestDebugSubscriber_ClientLeavesAndRejoinsDuringStart(t *testing.T) {
	f := &subFake{}
	active := true
	entered, release := make(chan struct{}), make(chan struct{})
	s := newTestSubscriber(f, &active)
	s.start = func(dc *DebugConsumer, ex string) error {
		close(entered)
		<-release
		return f.start(dc, ex)
	}
	done := make(chan struct{})
	go func() { s.Reconcile(); close(done) }()
	<-entered
	s.mu.Lock()
	active = false
	s.mu.Unlock()
	s.Reconcile() // the last client left: skipped while starting
	s.mu.Lock()
	active = true
	s.mu.Unlock()
	s.Reconcile() // a client rejoined: skipped too
	close(release)
	<-done
	if s.cur == nil || len(f.chans) != 1 || f.starts != 1 {
		t.Fatalf("cur=%v chans=%d starts=%d, want one running consumer", s.cur, len(f.chans), f.starts)
	}
	if c := f.chans[0].closes.Load(); c != 0 {
		t.Errorf("running consumer's channel closed %d times", c)
	}
	s.Stop()
	waitCloses(t, f.chans[0], 1)
}

// A slow broker channel close is done outside the mutex, so Reconcile is not
// held up; but Stop waits for a close another Reconcile already started, so
// shutdown never finishes before the old consumer's channel is closed.
func TestDebugSubscriber_StopWaitsForInFlightDetachClose(t *testing.T) {
	active := true
	slow := &slowCloseChannel{
		fakeChannel: &fakeChannel{deliveries: make(chan amqp.Delivery)},
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
	}
	s := newTestSubscriber(&subFake{}, &active)
	s.newConsumer = func() *DebugConsumer {
		return &DebugConsumer{broadcaster: newRecordingBroadcaster(), openChannel: func() (debugChannel, error) { return slow, nil }}
	}
	s.Reconcile()
	if s.cur == nil {
		t.Fatal("consumer not started")
	}
	active = false
	leaving := make(chan struct{})
	go func() { s.Reconcile(); close(leaving) }() // blocks in the slow close
	<-slow.entered

	s.Reconcile() // not held up by the in-flight close

	waiting := make(chan struct{}, 1)
	s.onWaitClosing = func() { waiting <- struct{}{} }
	stopped := make(chan struct{})
	go func() { s.Stop(); close(stopped) }()
	// Hold the close until Stop is at its wait on it, then check Stop really
	// stays blocked while the close is unfinished (it cannot return early when
	// it waits, so this never flakes; without the wait it returns at once).
	select {
	case <-waiting:
	case <-time.After(5 * time.Second):
		t.Fatal("Stop did not wait for the in-flight detach close")
	}
	select {
	case <-stopped:
		t.Fatal("Stop returned while a detached consumer's close was still in flight")
	case <-time.After(50 * time.Millisecond):
	}
	close(slow.release)
	<-stopped
	// slowCloseChannel counts a close only after release, so a Stop that did
	// not wait for the in-flight close could return before this is 1.
	if got := slow.closes.Load(); got != 1 {
		t.Fatalf("Stop returned with %d channel closes finished, want 1", got)
	}
	<-leaving
	waitCloses(t, slow.fakeChannel, 1)
	if len(s.closing) != 0 {
		t.Fatalf("closing set not drained: %d", len(s.closing))
	}
}

// Stop itself closes its consumer's channel outside the mutex, so a
// concurrent Reconcile is not held up by the slow close.
func TestDebugSubscriber_StopSlowClose_DoesNotBlockReconcile(t *testing.T) {
	active := true
	slow := &slowCloseChannel{
		fakeChannel: &fakeChannel{deliveries: make(chan amqp.Delivery)},
		entered:     make(chan struct{}),
		release:     make(chan struct{}),
	}
	s := newTestSubscriber(&subFake{}, &active)
	s.newConsumer = func() *DebugConsumer {
		return &DebugConsumer{broadcaster: newRecordingBroadcaster(), openChannel: func() (debugChannel, error) { return slow, nil }}
	}
	s.Reconcile()
	stopping := make(chan struct{})
	go func() { s.Stop(); close(stopping) }()
	<-slow.entered
	reconciled := make(chan struct{})
	go func() { s.Reconcile(); close(reconciled) }()
	select {
	case <-reconciled:
	case <-time.After(2 * time.Second):
		t.Fatal("Reconcile waited for Stop's slow close")
	}
	close(slow.release)
	<-stopping
	waitCloses(t, slow.fakeChannel, 1)
}

// The debug console shows every command and event as it crosses the broker. A payment method token
// is sensitive (anybody holding it can ask the provider to charge that method), so the console shows
// it masked, wherever it sits in the payload; payloads without one are passed on untouched.
func TestDebugPayloadsMaskThePaymentMethodToken(t *testing.T) {
	const token = "tok_mock_visa_4242"
	const masked = "tok_***4242"
	for name, tc := range map[string]struct {
		in   string
		want string
	}{
		"command":           {`{"cartId":"c1","paymentMethodToken":"` + token + `"}`, `{"cartId":"c1","paymentMethodToken":"` + masked + `"}`},
		"nested":            {`{"a":{"b":[{"paymentMethodToken":"` + token + `"}]}}`, `{"a":{"b":[{"paymentMethodToken":"` + masked + `"}]}}`},
		"not a string":      {`{"paymentMethodToken":42,"n":1.50}`, `{"paymentMethodToken":42,"n":1.50}`},
		"spaced":            {`{"paymentMethodToken" : "` + token + `"}`, `{"paymentMethodToken" : "` + masked + `"}`},
		"an escape":         {`{"paymentMethodToken":"a\u00e9b\"c"}`, `{"paymentMethodToken":"***"}`},
		"empty":             {`{"paymentMethodToken":""}`, `{"paymentMethodToken":""}`},
		"without the field": {`{"a":"paymentMethodToken"}`, `{"a":"paymentMethodToken"}`},
	} {
		t.Run(name, func(t *testing.T) {
			if got := string(objectPayload([]byte(tc.in))); got != tc.want {
				t.Errorf("objectPayload = %s, want %s", got, tc.want)
			}
			var in map[string]any
			_ = json.Unmarshal([]byte(tc.in), &in)
			if got := string(requestPayload(in)); strings.Contains(got, token) {
				t.Errorf("requestPayload leaks the token: %s", got)
			}
		})
	}
	// A body that is not an object is wrapped as text: the token is masked there too.
	if got := string(objectPayload([]byte(`[{"paymentMethodToken":"` + token + `"}]`))); strings.Contains(got, token) || !strings.Contains(got, masked) {
		t.Errorf("array body = %s", got)
	}
}
