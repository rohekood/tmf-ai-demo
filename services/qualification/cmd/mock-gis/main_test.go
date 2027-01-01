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

// brokerReadyTimeout bounds how long the shared broker may take to accept its first AMQP
// handshake after the container reports started.
const brokerReadyTimeout = time.Minute

// awaitBroker polls a real AMQP handshake until it succeeds or the deadline passes. The
// container's log-based wait strategy can report ready before the AMQP listener completes a
// handshake on a loaded CI runner, and the shared start-up result is cached, so one early
// failed dial would fail every test that uses the broker.
func awaitBroker(url string, timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	for {
		conn, e := amqp.Dial(url)
		if e == nil {
			return conn.Close()
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("broker not accepting AMQP connections after %s: %w", timeout, e)
		}
		time.Sleep(200 * time.Millisecond)
	}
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
		if rmqErr == nil {
			if e := awaitBroker(rmqURL, brokerReadyTimeout); e != nil {
				rmqErr = fmt.Errorf("rabbitmq container started but the broker is not ready: %w", e)
			}
		}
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
	consumed  chan struct{}
	mu        sync.Mutex
	pubs      []published
	bound     [][3]string
	closed    bool
	publishFn func() error
}

func newFakeChannel(failOn string) *fakeChannel {
	return &fakeChannel{failOn: failOn, msgs: make(chan amqp.Delivery, 4), consumed: make(chan struct{}, 1)}
}

func (f *fakeChannel) fail(op string) error {
	if f.failOn == op {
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
	select {
	case f.consumed <- struct{}{}:
	default:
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
	for _, op := range []string{"exchange", "queue", "bind", "consume"} {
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
	want := [3]string{"q.mock.gis.rpc", rabbitmq.QueryGISGeographyCheck, "ex.domain.market"}
	if len(conn.ch.bound) != 1 || conn.ch.bound[0] != want {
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

func TestServeGIS_Replies(t *testing.T) {
	cases := []struct {
		name, body  string
		inFootprint bool
	}{
		{"served city", `{"address":{"city":"Tallinn"}}`, true},
		{"nowhere is out of footprint", `{"address":{"city":"Nowhere"}}`, false},
		{"malformed body defaults to in footprint", `not json`, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			ch := newFakeChannel("")
			ack := &fakeAck{}
			msgs := make(chan amqp.Delivery, 1)
			msgs <- amqp.Delivery{Acknowledger: ack, ReplyTo: "reply-q", CorrelationId: "corr-1", Body: []byte(c.body)}
			close(msgs)
			logger, _ := testLogger()

			serveGIS(ch, msgs, logger)

			if len(ch.pubs) != 1 {
				t.Fatalf("expected one reply, got %d", len(ch.pubs))
			}
			p := ch.pubs[0]
			if p.exchange != "" || p.key != "reply-q" || p.msg.CorrelationId != "corr-1" || p.msg.ContentType != "application/json" {
				t.Fatalf("unexpected reply routing: %+v", p)
			}
			var resp struct {
				InFootprint bool   `json:"inFootprint"`
				ZoneID      string `json:"zoneId"`
				Technology  string `json:"technology"`
			}
			if err := json.Unmarshal(p.msg.Body, &resp); err != nil {
				t.Fatal(err)
			}
			if resp.InFootprint != c.inFootprint || resp.ZoneID != "ZONE_A" || resp.Technology != "GPON" {
				t.Fatalf("unexpected response %+v", resp)
			}
			if ack.acks != 1 || ack.nacks != 0 {
				t.Fatalf("acks=%d nacks=%d", ack.acks, ack.nacks)
			}
		})
	}
}

func TestServeGIS_NacksWhenReplyFails(t *testing.T) {
	ch := newFakeChannel("")
	ch.publishFn = func() error { return errBoom }
	ack := &fakeAck{}
	msgs := make(chan amqp.Delivery, 1)
	msgs <- amqp.Delivery{Acknowledger: ack, ReplyTo: "q", Body: []byte(`{}`)}
	close(msgs)
	logger, buf := testLogger()

	serveGIS(ch, msgs, logger)

	if ack.nacks != 1 || ack.acks != 0 {
		t.Fatalf("acks=%d nacks=%d", ack.acks, ack.nacks)
	}
	if !bytes.Contains([]byte(buf.String()), []byte("Failed to reply")) {
		t.Fatalf("missing log: %s", buf.String())
	}
}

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

// TestRun_EndToEnd answers a real RPC query through a real broker.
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
		raw, err = client.Request(reqCtx, rabbitmq.QueryGISGeographyCheck, map[string]any{"address": map[string]string{"city": "Nowhere"}})
		reqCancel()
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no reply from mock gis: %v", err)
		}
	}
	var resp struct {
		InFootprint bool `json:"inFootprint"`
	}
	if err := json.Unmarshal(raw, &resp); err != nil {
		t.Fatal(err)
	}
	if resp.InFootprint {
		t.Fatalf("Nowhere must be outside the footprint: %s", raw)
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("expected nil, got %v", err)
	}
}

// The mock does not rebuild its consumer after a connection loss: when the delivery channel
// closes while it still runs, run returns errConsumerLost (the process exits non-zero and the
// container restart policy starts a fresh one). A clean cancel still returns nil.
func TestRun_ExitsWhenTheDeliveryChannelCloses(t *testing.T) {
	conn := &fakeConn{ch: newFakeChannel("")}
	swapDial(t, conn, nil)
	done := make(chan error, 1)
	go func() { done <- run(context.Background(), env(nil)) }()
	<-conn.ch.consumed
	close(conn.ch.msgs)

	select {
	case err := <-done:
		if !errors.Is(err, errConsumerLost) {
			t.Fatalf("expected errConsumerLost, got %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not return after the delivery channel closed")
	}
	if !conn.ch.closed || !conn.closed {
		t.Fatal("channel and connection must be closed on return")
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
	time.Sleep(500 * time.Millisecond) // let the consumer start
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
	if err := rabbittest.AwaitConnectionName(base, "tmf-mock-gis", 30*time.Second, 200*time.Millisecond); err != nil {
		t.Fatal(err)
	}
}

func TestAwaitBroker_TimesOutWhenUnreachable(t *testing.T) {
	err := awaitBroker("amqp://guest:guest@127.0.0.1:1/", 0)
	if err == nil || !strings.Contains(err.Error(), "not accepting AMQP connections") {
		t.Fatalf("want a broker-not-ready error, got %v", err)
	}
}
