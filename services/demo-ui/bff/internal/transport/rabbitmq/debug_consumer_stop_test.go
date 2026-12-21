package rabbitmq

import (
	"errors"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
)

func newFakeConsumer(f *fakeChannel) *DebugConsumer {
	return &DebugConsumer{
		broadcaster: newRecordingBroadcaster(),
		openChannel: func() (debugChannel, error) { return f, nil },
	}
}

func waitCloses(t *testing.T, f *fakeChannel, want int32) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for f.closes.Load() < want && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	// Let a stray second close show up before asserting exactness.
	time.Sleep(20 * time.Millisecond)
	if got := f.closes.Load(); got != want {
		t.Fatalf("channel closed %d times, want %d", got, want)
	}
}

func TestDebugConsumer_Stop_ClosesChannelOnce(t *testing.T) {
	f := &fakeChannel{deliveries: make(chan amqp.Delivery)}
	dc := newFakeConsumer(f)
	if err := dc.StartSubscribing("x"); err != nil {
		t.Fatal(err)
	}
	dc.Stop()
	waitCloses(t, f, 1)
}

func TestDebugConsumer_Stop_Idempotent(t *testing.T) {
	f := &fakeChannel{deliveries: make(chan amqp.Delivery)}
	dc := newFakeConsumer(f)
	if err := dc.StartSubscribing("x"); err != nil {
		t.Fatal(err)
	}
	dc.Stop()
	dc.Stop()
	dc.Stop()
	waitCloses(t, f, 1)
}

func TestDebugConsumer_Stop_BeforeStartIsNoOpAndBlocksStart(t *testing.T) {
	f := &fakeChannel{deliveries: make(chan amqp.Delivery)}
	dc := newFakeConsumer(f)
	dc.Stop()
	if err := dc.StartSubscribing("x"); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatalf("err = %v, want a stopped error", err)
	}
	waitCloses(t, f, 0)
}

func TestDebugConsumer_StartSubscribing_Twice(t *testing.T) {
	f := &fakeChannel{deliveries: make(chan amqp.Delivery)}
	dc := newFakeConsumer(f)
	if err := dc.StartSubscribing("x"); err != nil {
		t.Fatal(err)
	}
	defer dc.Stop()
	if err := dc.StartSubscribing("x"); err == nil || !strings.Contains(err.Error(), "already") {
		t.Fatalf("err = %v, want an already-subscribed error", err)
	}
}

func TestDebugConsumer_DeliveryChannelClose_EndsLoopAndClosesChannelOnce(t *testing.T) {
	f := &fakeChannel{deliveries: make(chan amqp.Delivery)}
	dc := newFakeConsumer(f)
	if err := dc.StartSubscribing("x"); err != nil {
		t.Fatal(err)
	}
	close(f.deliveries) // broker drop
	waitCloses(t, f, 1)
	dc.Stop() // must not close a second time
	waitCloses(t, f, 1)
}

func TestDebugConsumer_StartSubscribing_FailureClosesChannel(t *testing.T) {
	for name, f := range map[string]*fakeChannel{
		"declare": {declareErr: errBoom},
		"bind":    {bindErr: errBoom},
		"consume": {consumeErr: errBoom},
	} {
		t.Run(name, func(t *testing.T) {
			dc := newFakeConsumer(f)
			if err := dc.StartSubscribing("x"); err == nil {
				t.Fatal("expected an error")
			}
			waitCloses(t, f, 1)
		})
	}
}

func TestDebugConsumer_HandleMessages_StopEndsLoop(t *testing.T) {
	dc := &DebugConsumer{broadcaster: newRecordingBroadcaster()}
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() { dc.handleMessages(stop, make(chan amqp.Delivery)); close(done) }()
	close(stop)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("loop did not end on stop")
	}
}

var errBoom = errors.New("boom")
