package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/rabbittest"
	"tmf/services/qualification/internal/infrastructure/amqpconn"

	amqp "github.com/rabbitmq/amqp091-go"
	tcrabbit "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
)

var errBoom = errors.New("boom")

var (
	rmqOnce sync.Once
	rmqURL  string
	rmqErr  error
	rmqC    *tcrabbit.RabbitMQContainer
)

// TestMain terminates the shared broker container before exiting.
func TestMain(m *testing.M) {
	code := m.Run()
	if rmqC != nil {
		_ = rmqC.Terminate(context.Background())
	}
	os.Exit(code)
}

// brokerURL lazily starts one RabbitMQ. Without a container runtime the tests
// that need it fail (they are not skipped).
func brokerURL(t *testing.T) string {
	t.Helper()
	rmqOnce.Do(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		c, err := tcrabbit.Run(ctx, "rabbitmq:3.12-management",
			tcrabbit.WithAdminUsername("guest"), tcrabbit.WithAdminPassword("guest"))
		if c != nil {
			rmqC = c
		}
		if err != nil {
			rmqErr = err
			return
		}
		rmqURL, rmqErr = c.AmqpURL(ctx)
	})
	if rmqErr != nil {
		t.Fatalf("cannot start rabbitmq: %v", rmqErr)
	}
	return rmqURL
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func testLogger() (*slog.Logger, *syncBuffer) {
	b := &syncBuffer{}
	return slog.New(slog.NewTextHandler(b, nil)), b
}

// fakeAck records the acknowledgement of a delivery.
type fakeAck struct{ acks, nacks int }

func (f *fakeAck) Ack(uint64, bool) error        { f.acks++; return nil }
func (f *fakeAck) Nack(uint64, bool, bool) error { f.nacks++; return nil }
func (f *fakeAck) Reject(uint64, bool) error     { return nil }

type published struct {
	exchange, key string
	msg           amqp.Publishing
}

// fakeChannel is an in-memory amqpconn.Channel. failOn names the call that fails.
type fakeChannel struct {
	failOn    string
	msgs      chan amqp.Delivery
	orderMsgs chan amqp.Delivery
	consumes  int
	consumed  chan struct{}
	mu        sync.Mutex
	pubs      []published
	bound     [][3]string
	closed    bool
	publishFn func() error
	calls     map[string]int
}

func newFakeChannel(failOn string) *fakeChannel {
	return &fakeChannel{failOn: failOn, msgs: make(chan amqp.Delivery, 4), orderMsgs: make(chan amqp.Delivery, 4), consumed: make(chan struct{}, 1)}
}

// fail reports errBoom when failOn is op (the first call) or "op#N" (the Nth
// call: #2 is the order-domain declaration, bind#3 the release binding).
func (f *fakeChannel) fail(op string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.calls == nil {
		f.calls = map[string]int{}
	}
	f.calls[op]++
	if f.failOn == op && f.calls[op] == 1 || f.failOn == fmt.Sprintf("%s#%d", op, f.calls[op]) {
		return errBoom
	}
	return nil
}

func (f *fakeChannel) ExchangeDeclare(string, string, bool, bool, bool, bool, amqp.Table) error {
	return f.fail("exchange")
}

func (f *fakeChannel) QueueDeclare(name string, _, _, _, _ bool, _ amqp.Table) (amqp.Queue, error) {
	return amqp.Queue{Name: name}, f.fail("queue")
}

func (f *fakeChannel) QueueBind(name, key, exchange string, _ bool, _ amqp.Table) error {
	f.bound = append(f.bound, [3]string{name, key, exchange})
	return f.fail("bind")
}

func (f *fakeChannel) Consume(string, string, bool, bool, bool, bool, amqp.Table) (<-chan amqp.Delivery, error) {
	if err := f.fail("consume"); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.consumes++
	n := f.consumes
	f.mu.Unlock()
	if n == 2 {
		select {
		case f.consumed <- struct{}{}:
		default:
		}
		return f.orderMsgs, nil
	}
	return f.msgs, nil
}

func (f *fakeChannel) PublishWithContext(_ context.Context, exchange, key string, _, _ bool, msg amqp.Publishing) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.pubs = append(f.pubs, published{exchange, key, msg})
	if f.publishFn != nil {
		return f.publishFn()
	}
	return nil
}

func (f *fakeChannel) Close() error { f.closed = true; return nil }

type fakeConn struct {
	ch         *fakeChannel
	channelErr error
	closed     bool
}

func (c *fakeConn) Channel() (amqpconn.Channel, error) {
	if c.channelErr != nil {
		return nil, c.channelErr
	}
	return c.ch, nil
}
func (c *fakeConn) Close() error { c.closed = true; return nil }

func swapDial(t *testing.T, conn *fakeConn, dialErr error) *string {
	t.Helper()
	var gotURL string
	old := dial
	dial = func(url string) (amqpconn.Connection, error) {
		gotURL = url
		if dialErr != nil {
			return nil, dialErr
		}
		return conn, nil
	}
	t.Cleanup(func() { dial = old })
	return &gotURL
}

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestRun_ErrorsAtEachSetupStep(t *testing.T) {
	ops := []string{"exchange", "queue", "bind", "consume", "exchange#2", "queue#2", "bind#2", "bind#3", "consume#2"}
	for _, op := range ops {
		t.Run(op, func(t *testing.T) {
			conn := &fakeConn{ch: newFakeChannel(op)}
			swapDial(t, conn, nil)
			if err := run(context.Background(), env(nil)); !errors.Is(err, errBoom) {
				t.Fatalf("expected boom, got %v", err)
			}
			if !conn.ch.closed || !conn.closed {
				t.Fatal("channel and connection must be closed on error")
			}
		})
	}
}

// An early return from setup must leave no consumer running: a delivery put on
// either consumer channel afterwards is never picked up or answered.
func TestRun_EarlyReturnLeavesNoConsumerRunning(t *testing.T) {
	for _, op := range []string{"exchange#2", "queue#2", "bind#2", "bind#3", "consume#2"} {
		t.Run(op, func(t *testing.T) {
			ch := newFakeChannel(op)
			swapDial(t, &fakeConn{ch: ch}, nil)
			if err := run(context.Background(), env(nil)); !errors.Is(err, errBoom) {
				t.Fatalf("expected boom, got %v", err)
			}
			ack := &fakeAck{}
			ch.msgs <- amqp.Delivery{Acknowledger: ack, ReplyTo: "reply"}
			ch.orderMsgs <- amqp.Delivery{Acknowledger: ack, RoutingKey: rabbitmq.CmdInventoryResourceReserve}
			time.Sleep(100 * time.Millisecond)
			if len(ch.msgs) != 1 || len(ch.orderMsgs) != 1 {
				t.Fatalf("a consumer is still running: %d/%d deliveries left", len(ch.msgs), len(ch.orderMsgs))
			}
			ch.mu.Lock()
			defer ch.mu.Unlock()
			if len(ch.pubs) != 0 {
				t.Fatalf("unexpected publishes: %v", ch.pubs)
			}
		})
	}
}

func TestRun_DialAndChannelErrors(t *testing.T) {
	swapDial(t, nil, errBoom)
	if err := run(context.Background(), env(nil)); !errors.Is(err, errBoom) {
		t.Fatalf("dial: expected boom, got %v", err)
	}

	conn := &fakeConn{channelErr: errBoom}
	swapDial(t, conn, nil)
	if err := run(context.Background(), env(nil)); !errors.Is(err, errBoom) {
		t.Fatalf("channel: expected boom, got %v", err)
	}
	if !conn.closed {
		t.Fatal("connection must be closed when no channel can be opened")
	}
}

func TestRun_DefaultsURLAndBindsQuery(t *testing.T) {
	conn := &fakeConn{ch: newFakeChannel("")}
	got := swapDial(t, conn, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := run(ctx, env(nil)); err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
	if *got != "amqp://guest:guest@localhost:5672/" {
		t.Fatalf("default url = %q", *got)
	}
	want := [][3]string{
		{"q.mock.inventory.rpc", rabbitmq.QueryInventoryResourceCapacity, "ex.domain.market"},
		{"q.mock.inventory.order", rabbitmq.CmdInventoryResourceReserve, "ex.domain.order"},
		{"q.mock.inventory.order", rabbitmq.CmdInventoryResourceRelease, "ex.domain.order"},
	}
	if len(conn.ch.bound) != 3 || conn.ch.bound[0] != want[0] || conn.ch.bound[1] != want[1] || conn.ch.bound[2] != want[2] {
		t.Fatalf("bindings = %v, want %v", conn.ch.bound, want)
	}
}

func TestRun_UsesConfiguredURL(t *testing.T) {
	conn := &fakeConn{ch: newFakeChannel("")}
	got := swapDial(t, conn, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := run(ctx, env(map[string]string{"RABBITMQ_URL": "amqp://x"})); err != nil || *got != "amqp://x" {
		t.Fatalf("err=%v url=%q", err, *got)
	}
}

func TestServeInventory_RepliesWithFreeCapacity(t *testing.T) {
	ch := newFakeChannel("")
	ack := &fakeAck{}
	msgs := make(chan amqp.Delivery, 1)
	msgs <- amqp.Delivery{Acknowledger: ack, ReplyTo: "reply-q", CorrelationId: "corr-1"}
	close(msgs)
	logger, _ := testLogger()

	serveInventory(ch, msgs, logger)

	if len(ch.pubs) != 1 {
		t.Fatalf("expected one reply, got %d", len(ch.pubs))
	}
	p := ch.pubs[0]
	if p.exchange != "" || p.key != "reply-q" || p.msg.CorrelationId != "corr-1" || p.msg.ContentType != "application/json" {
		t.Fatalf("unexpected reply routing: %+v", p)
	}
	var resp struct {
		Free int `json:"free"`
	}
	if err := json.Unmarshal(p.msg.Body, &resp); err != nil || resp.Free != 100 {
		t.Fatalf("response %s, err %v", p.msg.Body, err)
	}
	if ack.acks != 1 || ack.nacks != 0 {
		t.Fatalf("acks=%d nacks=%d", ack.acks, ack.nacks)
	}
}

func TestServeInventory_NacksWhenReplyFails(t *testing.T) {
	ch := newFakeChannel("")
	ch.publishFn = func() error { return errBoom }
	ack := &fakeAck{}
	msgs := make(chan amqp.Delivery, 1)
	msgs <- amqp.Delivery{Acknowledger: ack, ReplyTo: "q"}
	close(msgs)
	logger, buf := testLogger()

	serveInventory(ch, msgs, logger)

	if ack.nacks != 1 || ack.acks != 0 {
		t.Fatalf("acks=%d nacks=%d", ack.acks, ack.nacks)
	}
	if !strings.Contains(buf.String(), "Failed to reply") {
		t.Fatalf("missing log: %s", buf.String())
	}
}

func TestServeReservations(t *testing.T) {
	cases := []struct {
		name, body, wantSaga string
		publishErr, ackErr   error
		wantLogs             []string
	}{
		{name: "echoes the saga id", body: `{"sagaId":"saga-7"}`, wantSaga: "saga-7"},
		{name: "malformed body yields an empty id", body: `not json`, wantSaga: ""},
		{name: "publish failure is logged and the command still acked", body: `{"sagaId":"s"}`, wantSaga: "s",
			publishErr: errBoom, wantLogs: []string{"Failed to publish reservation event"}},
		{name: "ack failure is logged", body: `{"sagaId":"s"}`, wantSaga: "s",
			ackErr: errBoom, wantLogs: []string{"Failed to Ack order command"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ch := newFakeChannel("")
			if c.publishErr != nil {
				ch.publishFn = func() error { return c.publishErr }
			}
			ack := &errAck{err: c.ackErr}
			msgs := make(chan amqp.Delivery, 1)
			msgs <- amqp.Delivery{Acknowledger: ack, RoutingKey: rabbitmq.CmdInventoryResourceReserve, Body: []byte(c.body)}
			close(msgs)
			logger, buf := testLogger()

			serveReservations(ch, "ex.domain.order", msgs, logger)

			if len(ch.pubs) != 1 {
				t.Fatalf("expected one event, got %d", len(ch.pubs))
			}
			p := ch.pubs[0]
			if p.exchange != "ex.domain.order" || p.key != rabbitmq.EvtInventoryResourceReserved {
				t.Fatalf("unexpected routing: %+v", p)
			}
			var resp map[string]string
			if err := json.Unmarshal(p.msg.Body, &resp); err != nil || resp["orderId"] != c.wantSaga {
				t.Fatalf("response %s, err %v", p.msg.Body, err)
			}
			if ack.acks != 1 {
				t.Fatalf("acks = %d", ack.acks)
			}
			logs := buf.String()
			if !strings.Contains(logs, "Received Inventory Reserve Command") {
				t.Fatalf("missing receive log: %s", logs)
			}
			for _, want := range c.wantLogs {
				if !strings.Contains(logs, want) {
					t.Fatalf("missing %q in log: %s", want, logs)
				}
			}
		})
	}
}

func TestServeReservations_ReleaseReplies(t *testing.T) {
	cases := []struct {
		name, body, wantSaga string
		publishErr, ackErr   error
		wantLogs             []string
	}{
		{name: "confirms the release for the saga", body: `{"sagaId":"saga-9","reason":"PaymentDeclined"}`, wantSaga: "saga-9"},
		{name: "malformed body yields an empty id", body: `not json`, wantSaga: ""},
		{name: "publish failure is logged and the command still acked", body: `{"sagaId":"s"}`, wantSaga: "s",
			publishErr: errBoom, wantLogs: []string{"Failed to publish release event"}},
		{name: "ack failure is logged", body: `{"sagaId":"s"}`, wantSaga: "s",
			ackErr: errBoom, wantLogs: []string{"Failed to Ack order command"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ch := newFakeChannel("")
			if c.publishErr != nil {
				ch.publishFn = func() error { return c.publishErr }
			}
			ack := &errAck{err: c.ackErr}
			msgs := make(chan amqp.Delivery, 1)
			msgs <- amqp.Delivery{Acknowledger: ack, RoutingKey: rabbitmq.CmdInventoryResourceRelease, Body: []byte(c.body)}
			close(msgs)
			logger, buf := testLogger()

			serveReservations(ch, "ex.domain.order", msgs, logger)

			if len(ch.pubs) != 1 {
				t.Fatalf("expected one event, got %d", len(ch.pubs))
			}
			p := ch.pubs[0]
			if p.exchange != "ex.domain.order" || p.key != rabbitmq.EvtInventoryResourceReleased {
				t.Fatalf("unexpected routing: %+v", p)
			}
			var resp map[string]string
			if err := json.Unmarshal(p.msg.Body, &resp); err != nil || resp["sagaId"] != c.wantSaga {
				t.Fatalf("response %s, err %v", p.msg.Body, err)
			}
			if ack.acks != 1 {
				t.Fatalf("acks = %d", ack.acks)
			}
			logs := buf.String()
			if !strings.Contains(logs, "Received Inventory Release Command") {
				t.Fatalf("missing receive log: %s", logs)
			}
			for _, want := range c.wantLogs {
				if !strings.Contains(logs, want) {
					t.Fatalf("missing %q in log: %s", want, logs)
				}
			}
		})
	}
}

// errAck acks with a configurable error.
type errAck struct {
	err  error
	acks int
}

func (e *errAck) Ack(uint64, bool) error        { e.acks++; return e.err }
func (e *errAck) Nack(uint64, bool, bool) error { return nil }
func (e *errAck) Reject(uint64, bool) error     { return nil }

func TestMain_ExitsNonZeroOnFailure(t *testing.T) {
	swapDial(t, nil, errBoom)
	var codes []int
	var events []string
	old, oldSleep := osExit, sleep
	osExit = func(c int) { codes = append(codes, c); events = append(events, "exit") }
	sleep = func(d time.Duration) {
		if d != 2*time.Second {
			t.Errorf("pause = %v, want 2s", d)
		}
		events = append(events, "sleep")
	}
	t.Cleanup(func() { osExit, sleep = old, oldSleep })

	main()

	if len(codes) != 1 || codes[0] != 1 {
		t.Fatalf("expected exit(1), got %v", codes)
	}
	if len(events) != 2 || events[0] != "sleep" {
		t.Fatalf("expected the pause before the exit, got %v", events)
	}
}

func TestMain_StopsOnSigterm(t *testing.T) {
	conn := &fakeConn{ch: newFakeChannel("")}
	swapDial(t, conn, nil)
	var codes []int
	old := osExit
	osExit = func(c int) { codes = append(codes, c) }
	t.Cleanup(func() { osExit = old })

	// Keep the test process alive whatever the timing of the signal.
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGTERM)
	defer signal.Stop(guard)

	go func() {
		<-conn.ch.consumed
		_ = syscall.Kill(os.Getpid(), syscall.SIGTERM)
	}()
	done := make(chan struct{})
	go func() { main(); close(done) }()
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("main did not return after SIGTERM")
	}
	if len(codes) != 0 {
		t.Fatalf("expected no exit, got %v", codes)
	}
}

// TestRun_EndToEnd answers a capacity query and a reserve command through a real broker.
func TestRun_EndToEnd(t *testing.T) {
	url := brokerURL(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(ctx, env(map[string]string{"RABBITMQ_URL": url})) }()

	client, err := rabbitmq.NewRPCClient(url, rabbitmq.WithExchange("ex.domain.market"), rabbitmq.WithReplyQueue(rabbitmq.DirectReplyToQueue))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Close() }()

	var raw []byte
	deadline := time.Now().Add(60 * time.Second)
	for {
		reqCtx, reqCancel := context.WithTimeout(ctx, 3*time.Second)
		raw, err = client.Request(reqCtx, rabbitmq.QueryInventoryResourceCapacity, map[string]any{})
		reqCancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no reply from mock inventory: %v", err)
		}
	}
	var resp struct {
		Free int `json:"free"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil || resp.Free != 100 {
		t.Fatalf("response %s, err %v", raw, err)
	}

	// Reserve command: observe the reserved event on the order exchange.
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	if err != nil {
		t.Fatal(err)
	}
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.QueueBind(q.Name, rabbitmq.EvtInventoryResourceReserved, "ex.domain.order", false, nil); err != nil {
		t.Fatal(err)
	}
	events, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.PublishWithContext(ctx, "ex.domain.order", rabbitmq.CmdInventoryResourceReserve, false, false,
		amqp.Publishing{Body: []byte(`{"sagaId":"saga-e2e"}`)}); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-events:
		if !strings.Contains(string(d.Body), "saga-e2e") {
			t.Fatalf("unexpected event %s", d.Body)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no reserved event")
	}

	// Release command: the released event echoes the saga id.
	qr, err := ch.QueueDeclare("", false, true, true, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.QueueBind(qr.Name, rabbitmq.EvtInventoryResourceReleased, "ex.domain.order", false, nil); err != nil {
		t.Fatal(err)
	}
	released, err := ch.Consume(qr.Name, "", true, false, false, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := ch.PublishWithContext(ctx, "ex.domain.order", rabbitmq.CmdInventoryResourceRelease, false, false,
		amqp.Publishing{Body: []byte(`{"sagaId":"saga-e2e","reason":"PaymentDeclined"}`)}); err != nil {
		t.Fatal(err)
	}
	select {
	case d := <-released:
		if !strings.Contains(string(d.Body), "saga-e2e") {
			t.Fatalf("unexpected event %s", d.Body)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("no released event")
	}

	cancel()
	if err := <-done; err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

// A routing key that is neither reserve nor release (a future extra binding) is
// acked and logged, never answered with a bogus reservation.
func TestServeReservations_UnknownCommandIsAckedAndIgnored(t *testing.T) {
	for _, ackErr := range []error{nil, errBoom} {
		ch := newFakeChannel("")
		ack := &errAck{err: ackErr}
		msgs := make(chan amqp.Delivery, 1)
		msgs <- amqp.Delivery{Acknowledger: ack, RoutingKey: "cmd.inventory.resource.audit", Body: []byte(`{"sagaId":"s"}`)}
		close(msgs)
		logger, buf := testLogger()

		serveReservations(ch, "ex.domain.order", msgs, logger)

		if len(ch.pubs) != 0 {
			t.Fatalf("published %d events for an unknown command", len(ch.pubs))
		}
		if ack.acks != 1 {
			t.Fatalf("acks = %d, want 1", ack.acks)
		}
		logs := buf.String()
		if !strings.Contains(logs, "Ignoring unknown inventory command") || !strings.Contains(logs, "cmd.inventory.resource.audit") {
			t.Fatalf("missing ignore log: %s", logs)
		}
		if ackErr != nil && !strings.Contains(logs, "Failed to Ack order command") {
			t.Fatalf("missing ack failure log: %s", logs)
		}
	}
}

// The mock does not rebuild its consumers after a connection loss: when either delivery
// channel closes while it still runs, run returns errConsumerLost (the process exits non-zero
// and the container restart policy starts a fresh one).
func TestRun_ExitsWhenADeliveryChannelCloses(t *testing.T) {
	for _, name := range []string{"rpc", "order"} {
		t.Run(name, func(t *testing.T) {
			conn := &fakeConn{ch: newFakeChannel("")}
			swapDial(t, conn, nil)
			done := make(chan error, 1)
			go func() { done <- run(context.Background(), env(nil)) }()
			<-conn.ch.consumed
			if name == "rpc" {
				close(conn.ch.msgs)
			} else {
				close(conn.ch.orderMsgs)
			}

			select {
			case err := <-done:
				if !errors.Is(err, errConsumerLost) {
					t.Fatalf("expected errConsumerLost, got %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("run did not return after a delivery channel closed")
			}
			if !conn.ch.closed || !conn.closed {
				t.Fatal("channel and connection must be closed on return")
			}
		})
	}
}

// Against a real broker: closing the connection under the running mock ends run with
// errConsumerLost.
func TestRun_ExitsWhenTheBrokerConnectionIsLost(t *testing.T) {
	url := brokerURL(t)
	connCh := make(chan amqpconn.Connection, 1)
	old := dial
	dial = func(u string) (amqpconn.Connection, error) {
		c, err := old(u)
		if err == nil {
			connCh <- c
		}
		return c, err
	}
	t.Cleanup(func() { dial = old })

	done := make(chan error, 1)
	go func() { done <- run(context.Background(), env(map[string]string{"RABBITMQ_URL": url})) }()
	conn := <-connCh
	time.Sleep(500 * time.Millisecond) // let the consumers start
	_ = conn.Close()

	select {
	case err := <-done:
		if !errors.Is(err, errConsumerLost) {
			t.Fatalf("expected errConsumerLost, got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not return after the connection was lost")
	}
}

// The default dial (not the test seam) names the connection on the broker.
func TestDefaultDial_NamesTheBrokerConnection(t *testing.T) {
	conn, err := dial(brokerURL(t))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	base, err := rmqC.PortEndpoint(context.Background(), "15672/tcp", "http")
	if err != nil {
		t.Fatal(err)
	}
	if err := rabbittest.AwaitConnectionName(base, "tmf-mock-inventory", 30*time.Second, 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

// The capacity reply carries every field of the response in docs/interfaces/inventory.json (total,
// used, reserved, free) and nothing else, and the figures add up.
func TestServeInventory_ReplyMatchesCapacityContract(t *testing.T) {
	raw, err := os.ReadFile("../../../../docs/interfaces/inventory.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]struct {
		Response map[string]string `json:"response"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	contract := doc["query.inventory.resource.capacity"].Response
	if len(contract) == 0 {
		t.Fatal("contract has no capacity response")
	}

	ch := newFakeChannel("")
	msgs := make(chan amqp.Delivery, 1)
	msgs <- amqp.Delivery{Acknowledger: &fakeAck{}, ReplyTo: "reply-q"}
	close(msgs)
	logger, _ := testLogger()
	serveInventory(ch, msgs, logger)

	var resp map[string]any
	if err := json.Unmarshal(ch.pubs[0].msg.Body, &resp); err != nil {
		t.Fatalf("reply %s: %v", ch.pubs[0].msg.Body, err)
	}
	if len(resp) != len(contract) {
		t.Errorf("reply %v does not have exactly the contract fields %v", resp, contract)
	}
	for field, typ := range contract {
		got, ok := resp[field]
		if !ok {
			t.Errorf("reply lacks contract field %q", field)
			continue
		}
		// The contract types are "integer" here: a JSON number with no fraction.
		if typ != "integer" {
			t.Fatalf("contract field %q has type %q; extend this test", field, typ)
		}
		if n, isNum := got.(float64); !isNum || n != float64(int64(n)) {
			t.Errorf("reply field %q = %v (%T), contract type is %s", field, got, got, typ)
		}
	}
	num := func(k string) float64 { n, _ := resp[k].(float64); return n }
	if num("total") != num("used")+num("reserved")+num("free") {
		t.Errorf("figures do not add up: %v", resp)
	}
}

// The reserved and released replies carry exactly the payload fields docs/interfaces/inventory.json
// lists for them (reserved: orderId, which holds the sagaId; released: sagaId).
func TestServeReservations_RepliesMatchEventContracts(t *testing.T) {
	raw, err := os.ReadFile("../../../../docs/interfaces/inventory.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]struct {
		Payload map[string]any `json:"payload"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	for cmd, evt := range map[string]string{
		rabbitmq.CmdInventoryResourceReserve: rabbitmq.EvtInventoryResourceReserved,
		rabbitmq.CmdInventoryResourceRelease: rabbitmq.EvtInventoryResourceReleased,
	} {
		contract := doc[evt].Payload
		if len(contract) == 0 {
			t.Fatalf("docs/interfaces/inventory.json has no payload for %s", evt)
		}
		ch := newFakeChannel("")
		msgs := make(chan amqp.Delivery, 1)
		msgs <- amqp.Delivery{Acknowledger: &errAck{}, RoutingKey: cmd, Body: []byte(`{"sagaId":"saga-c"}`)}
		close(msgs)
		logger, _ := testLogger()
		serveReservations(ch, "ex.domain.order", msgs, logger)

		var resp map[string]string
		if err := json.Unmarshal(ch.pubs[0].msg.Body, &resp); err != nil {
			t.Fatal(err)
		}
		if len(resp) != len(contract) {
			t.Errorf("%s reply %v does not have exactly the contract fields %v", evt, resp, contract)
		}
		for field := range contract {
			if resp[field] != "saga-c" {
				t.Errorf("%s reply %v: contract field %q should carry the sagaId", evt, resp, field)
			}
		}
	}
}
