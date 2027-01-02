package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/contract"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/testcontainers/testcontainers-go"
	tcrabbit "github.com/testcontainers/testcontainers-go/modules/rabbitmq"
	"github.com/testcontainers/testcontainers-go/wait"
)

var (
	sharedRabbitOnce sync.Once
	sharedRabbitURL  string
	sharedRabbitErr  error
	sharedRabbit     *tcrabbit.RabbitMQContainer
)

// TestMain terminates the shared broker container before exiting.
func TestMain(m *testing.M) {
	code := m.Run()
	if sharedRabbit != nil {
		_ = sharedRabbit.Terminate(context.Background())
	}
	os.Exit(code)
}

// rabbitURL lazily starts one RabbitMQ for the tests that need a live broker.
// Without a container runtime the tests fail (they are not skipped).
func rabbitURL(t *testing.T) string {
	t.Helper()
	sharedRabbitOnce.Do(func() {
		ctx := context.Background()
		c, err := tcrabbit.Run(ctx, "rabbitmq:3-management",
			testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(90*time.Second)))
		if c != nil {
			sharedRabbit = c
		}
		if err != nil {
			sharedRabbitErr = err
			return
		}
		sharedRabbitURL, sharedRabbitErr = c.AmqpURL(ctx)
		if sharedRabbitErr == nil {
			if e := awaitBroker(sharedRabbitURL, brokerReadyTimeout); e != nil {
				sharedRabbitErr = fmt.Errorf("rabbitmq container started but the broker is not ready: %w", e)
			}
		}
	})
	if sharedRabbitErr != nil {
		t.Fatalf("cannot start rabbitmq: %v", sharedRabbitErr)
	}
	return sharedRabbitURL
}

// syncBuffer is a log sink safe for the concurrent run goroutine.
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

func newLogger() (*slog.Logger, *syncBuffer) {
	b := &syncBuffer{}
	return slog.New(slog.NewTextHandler(b, nil)), b
}

type fakePublisher struct {
	published      []published
	publishErr     error
	declareErr     error
	closeErr       error
	declaredNames  []string
	closeCallCount int
}

type published struct {
	exchange, key string
	body          any
}

func (f *fakePublisher) Publish(_ context.Context, exchange, key string, body any) error {
	f.published = append(f.published, published{exchange, key, body})
	return f.publishErr
}
func (f *fakePublisher) PublishToQueue(context.Context, string, string, any) error { return nil }
func (f *fakePublisher) DeclareTopicExchange(name string, _, _, _, _ bool) error {
	f.declaredNames = append(f.declaredNames, name)
	return f.declareErr
}
func (f *fakePublisher) Close() error { f.closeCallCount++; return f.closeErr }

type fakeConsumer struct {
	subscribeErr   error
	closeErr       error
	closeCallCount int
	topics         []string
}

func (f *fakeConsumer) Subscribe(topic string, _ rabbitmq.ConsumerHandler) error {
	f.topics = append(f.topics, topic)
	return f.subscribeErr
}
func (f *fakeConsumer) Close() error { f.closeCallCount++; return f.closeErr }

// swapConstructors replaces the consumer and publisher constructors with fakes. The consumers'
// connection is a real one on the shared broker (the supervisor needs an *amqp.Connection);
// the consumer built on it is the fake.
func swapConstructors(t *testing.T, c *fakeConsumer, cErr error, p *fakePublisher, pErr error) {
	t.Helper()
	oldC, oldP, oldD := newConsumerFunc, newPublisher, dialRabbit
	newConsumerFunc = func(*amqp.Connection, string, string, ...rabbitmq.ConsumerOption) (rabbitmq.Consumer, error) {
		if cErr != nil {
			return nil, cErr
		}
		return c, nil
	}
	newPublisher = func(string) (rabbitmq.Publisher, error) {
		if pErr != nil {
			return nil, pErr
		}
		return p, nil
	}
	dialRabbit = func(string) (*amqp.Connection, error) { return amqp.Dial(rabbitURL(t)) }
	t.Cleanup(func() { newConsumerFunc, newPublisher, dialRabbit = oldC, oldP, oldD })
}

func TestPaymentHandler_AuthorizesAtOrBelowThreshold(t *testing.T) {
	for _, amount := range []string{`0`, `0.01`, `999.99`, `1000`} {
		pub := &fakePublisher{}
		logger, _ := newLogger()
		h := paymentHandler(pub, logger, newLedger())

		if err := h(context.Background(), []byte(`{"sagaId":"s-1","amount":{"value":`+amount+`,"currency":"EUR"},"paymentMethodToken":"tok","description":"d"}`)); err != nil {
			t.Fatalf("amount %s: unexpected error %v", amount, err)
		}
		if len(pub.published) != 1 {
			t.Fatalf("amount %s: expected 1 event, got %d", amount, len(pub.published))
		}
		got := pub.published[0]
		if got.exchange != orderExchange || got.key != rabbitmq.EvtPaymentTransactionAuthorized {
			t.Fatalf("amount %s: unexpected publish %+v", amount, got)
		}
		if body := got.body.(map[string]string); body["sagaId"] != "s-1" {
			t.Fatalf("sagaId not propagated: %v", body)
		}
	}
}

func TestPaymentHandler_DeclinesAboveThreshold(t *testing.T) {
	pub := &fakePublisher{}
	logger, logs := newLogger()

	if err := paymentHandler(pub, logger, newLedger())(context.Background(), []byte(`{"sagaId":"s-2","amount":{"value":1000.01,"currency":"EUR"}}`)); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(pub.published) != 1 || pub.published[0].key != rabbitmq.EvtPaymentTransactionDeclined {
		t.Fatalf("expected declined event, got %+v", pub.published)
	}
	if !strings.Contains(logs.String(), "s-2") {
		t.Fatalf("expected the payment to be logged: %s", logs.String())
	}
}

func TestPaymentHandler_RejectsMalformedPayload(t *testing.T) {
	pub := &fakePublisher{}
	logger, _ := newLogger()

	if err := paymentHandler(pub, logger, newLedger())(context.Background(), []byte(`not json`)); err == nil {
		t.Fatal("expected an error for a malformed command")
	}
	if len(pub.published) != 0 {
		t.Fatalf("nothing must be published for a malformed command: %+v", pub.published)
	}
}

func TestPaymentHandler_PropagatesPublishError(t *testing.T) {
	boom := errors.New("publish failed")
	pub := &fakePublisher{publishErr: boom}
	logger, _ := newLogger()

	err := paymentHandler(pub, logger, newLedger())(context.Background(), []byte(`{"sagaId":"s","amount":1}`))
	if !errors.Is(err, boom) {
		t.Fatalf("expected publish error, got %v", err)
	}
}

// The void is idempotent: voiding an authorised payment voids it, a repeat or a saga with nothing
// authorised changes nothing, and every command is answered with evt.payment.voided and the
// outcome so the compensation is observable.
func TestVoidHandler_IsIdempotent(t *testing.T) {
	pub := &fakePublisher{}
	logger, logs := newLogger()
	l := newLedger()
	if err := paymentHandler(pub, logger, l)(context.Background(), []byte(`{"sagaId":"s-ok","amount":10}`)); err != nil {
		t.Fatal(err)
	}
	// A declined payment authorises nothing, so there is nothing to void.
	if err := paymentHandler(pub, logger, l)(context.Background(), []byte(`{"sagaId":"s-declined","amount":5000}`)); err != nil {
		t.Fatal(err)
	}
	pub.published = nil

	void := voidHandler(pub, logger, l)
	for _, tc := range []struct{ saga, want string }{
		{"s-ok", voidResultVoided},
		{"s-ok", voidResultAlreadyVoided}, // redelivery
		{"s-unknown", voidResultNotAuthorized},
		{"s-declined", voidResultNotAuthorized},
	} {
		if err := void(context.Background(), []byte(`{"sagaId":"`+tc.saga+`","reason":"SagaTimedOut"}`)); err != nil {
			t.Fatalf("%s: %v", tc.saga, err)
		}
		got := pub.published[len(pub.published)-1]
		body, _ := got.body.(map[string]string)
		if got.exchange != orderExchange || got.key != rabbitmq.EvtPaymentVoided || body["sagaId"] != tc.saga || body["result"] != tc.want {
			t.Errorf("%s: published %+v, want %s", tc.saga, got, tc.want)
		}
	}
	if len(pub.published) != 4 {
		t.Errorf("every void is answered: %d events", len(pub.published))
	}
	if !strings.Contains(logs.String(), "Voiding Payment") || !strings.Contains(logs.String(), "SagaTimedOut") {
		t.Errorf("the void must be logged: %s", logs.String())
	}
}

// A repeated authorize (redelivery) never un-voids a voided authorisation.
func TestLedger_RepeatedAuthorizeKeepsVoid(t *testing.T) {
	l := newLedger()
	l.authorize("s")
	if got := l.void("s"); got != voidResultVoided {
		t.Fatalf("void = %s", got)
	}
	l.authorize("s")
	if got := l.void("s"); got != voidResultAlreadyVoided {
		t.Errorf("void after a repeated authorize = %s, want already_voided", got)
	}
}

func TestVoidHandler_RejectsMalformedPayload(t *testing.T) {
	pub := &fakePublisher{}
	logger, _ := newLogger()
	if err := voidHandler(pub, logger, newLedger())(context.Background(), []byte(`not json`)); err == nil {
		t.Fatal("expected an error for a malformed command")
	}
	if len(pub.published) != 0 {
		t.Fatalf("nothing must be published: %+v", pub.published)
	}
}

func TestVoidHandler_PropagatesPublishError(t *testing.T) {
	boom := errors.New("publish failed")
	pub := &fakePublisher{publishErr: boom}
	logger, _ := newLogger()
	err := voidHandler(pub, logger, newLedger())(context.Background(), []byte(`{"sagaId":"s"}`))
	if !errors.Is(err, boom) {
		t.Fatalf("expected publish error, got %v", err)
	}
}

func TestRun_InitialisationFailures(t *testing.T) {
	boom := errors.New("boom")
	cases := []struct {
		name         string
		cons         *fakeConsumer
		consErr      error
		pub          *fakePublisher
		pubErr       error
		wantMsg      string
		wantConsumer int // expected consumer Close calls
		wantLogged   string
	}{
		{name: "consumer", consErr: boom, cons: &fakeConsumer{}, pub: &fakePublisher{}, wantMsg: "create consumer"},
		{name: "publisher", cons: &fakeConsumer{}, pub: &fakePublisher{}, pubErr: boom, wantMsg: "create publisher"},
		{name: "declare", cons: &fakeConsumer{}, pub: &fakePublisher{declareErr: boom}, wantMsg: "declare exchange"},
		{name: "subscribe", cons: &fakeConsumer{subscribeErr: boom}, pub: &fakePublisher{}, wantMsg: "subscribe", wantConsumer: 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			swapConstructors(t, tc.cons, tc.consErr, tc.pub, tc.pubErr)
			logger, _ := newLogger()

			err := run(context.Background(), "amqp://ignored", logger)
			if !errors.Is(err, boom) || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("expected %q wrapping boom, got %v", tc.wantMsg, err)
			}
			if tc.cons.closeCallCount != tc.wantConsumer {
				t.Fatalf("consumer closed %d times, want %d", tc.cons.closeCallCount, tc.wantConsumer)
			}
			if tc.pubErr == nil && tc.pub.closeCallCount != 1 {
				t.Fatalf("publisher must be closed on failure, closed %d times", tc.pub.closeCallCount)
			}
		})
	}
}

func TestRun_BrokerDialFails(t *testing.T) {
	boom := errors.New("broker down")
	pub := &fakePublisher{}
	swapConstructors(t, &fakeConsumer{}, nil, pub, nil)
	dialRabbit = func(string) (*amqp.Connection, error) { return nil, boom }
	logger, _ := newLogger()

	err := run(context.Background(), "amqp://ignored", logger)
	if !errors.Is(err, boom) || !strings.Contains(err.Error(), "connect to RabbitMQ") {
		t.Fatalf("expected a connect error wrapping boom, got %v", err)
	}
	if pub.closeCallCount != 1 {
		t.Fatalf("publisher must be closed on failure, closed %d times", pub.closeCallCount)
	}
}

func TestRun_LogsCloseErrorsAndStopsOnCancel(t *testing.T) {
	cons := &fakeConsumer{closeErr: errors.New("consumer close failed")}
	pub := &fakePublisher{closeErr: errors.New("publisher close failed")}
	swapConstructors(t, cons, nil, pub, nil)
	logger, logs := newLogger()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := run(ctx, "amqp://ignored", logger); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := slices.Clone(cons.topics)
	slices.Sort(got)
	if want := []string{rabbitmq.CmdPaymentTransactionAuthorize, rabbitmq.CmdPaymentVoid}; !slices.Equal(got, want) {
		t.Fatalf("subscribed to %q, want %q", got, want)
	}
	if len(pub.declaredNames) != 1 || pub.declaredNames[0] != orderExchange {
		t.Fatalf("exchange not declared: %v", pub.declaredNames)
	}
	out := logs.String()
	for _, want := range []string{"Mock Billing Started", "consumer close failed", "publisher close failed"} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q:\n%s", want, out)
		}
	}
}

func swapExit(t *testing.T) *[]int {
	t.Helper()
	var codes []int
	old := osExit
	osExit = func(c int) { codes = append(codes, c) }
	t.Cleanup(func() { osExit = old })
	return &codes
}

func TestMain_ExitsNonZeroOnFailure(t *testing.T) {
	codes := swapExit(t)
	swapConstructors(t, nil, nil, nil, errors.New("no broker"))
	t.Setenv("RABBITMQ_URL", "amqp://custom")

	main()

	if len(*codes) != 1 || (*codes)[0] != 1 {
		t.Fatalf("expected exit(1), got %v", *codes)
	}
}

func TestMain_DefaultsURLWhenUnset(t *testing.T) {
	codes := swapExit(t)
	var gotURL string
	swapConstructors(t, nil, nil, &fakePublisher{}, nil)
	dialRabbit = func(url string) (*amqp.Connection, error) {
		gotURL = url
		return nil, errors.New("stop here")
	}
	t.Setenv("RABBITMQ_URL", "")

	main()

	if gotURL != defaultRabbitMQURL {
		t.Fatalf("expected default URL, got %q", gotURL)
	}
	if len(*codes) != 1 {
		t.Fatalf("expected the failure to exit, got %v", *codes)
	}
}

func TestMain_DoesNotExitOnGracefulStop(t *testing.T) {
	codes := swapExit(t)
	swapConstructors(t, &fakeConsumer{}, nil, &fakePublisher{}, nil)
	// Deliver SIGTERM to ourselves once main is running; NotifyContext turns it
	// into a graceful stop.
	go func() {
		time.Sleep(200 * time.Millisecond)
		p, _ := os.FindProcess(os.Getpid())
		_ = p.Signal(os.Interrupt)
	}()

	main()

	if len(*codes) != 0 {
		t.Fatalf("graceful stop must not exit, got %v", *codes)
	}
}

// TestRun_EndToEnd runs the real service against a real broker: a command
// below the threshold is authorized, one above it is declined, and a void of
// the authorised payment is confirmed (once voided, then as already voided).
func TestRun_EndToEnd(t *testing.T) {
	url := rabbitURL(t)
	logger, logs := newLogger()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, url, logger) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run returned %v after cancel", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("run did not stop after cancel")
		}
	})

	deadline := time.Now().Add(30 * time.Second)
	for !strings.Contains(logs.String(), "Mock Billing Started") {
		select {
		case err := <-done:
			t.Fatalf("run exited early: %v", err)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("mock billing did not start:\n%s", logs.String())
		}
		time.Sleep(50 * time.Millisecond)
	}

	results := make(chan [3]string, 8)
	probe, err := rabbitmq.NewConsumer(url, orderExchange, "q.test.probe")
	if err != nil {
		t.Fatalf("probe consumer: %v", err)
	}
	defer func() { _ = probe.Close() }()
	for _, key := range []string{rabbitmq.EvtPaymentTransactionAuthorized, rabbitmq.EvtPaymentTransactionDeclined, rabbitmq.EvtPaymentVoided} {
		if err := probe.Subscribe(key, func(_ context.Context, payload []byte) error {
			var evt map[string]string
			if err := json.Unmarshal(payload, &evt); err != nil {
				return err
			}
			results <- [3]string{key, evt["sagaId"], evt["result"]}
			return nil
		}); err != nil {
			t.Fatalf("probe subscribe: %v", err)
		}
	}

	pub, err := rabbitmq.NewPublisher(url)
	if err != nil {
		t.Fatalf("publisher: %v", err)
	}
	defer func() { _ = pub.Close() }()
	send := func(sagaID string, amount float64) {
		t.Helper()
		body := map[string]any{"sagaId": sagaID, "amount": amount}
		if err := pub.Publish(context.Background(), orderExchange, rabbitmq.CmdPaymentTransactionAuthorize, body); err != nil {
			t.Fatalf("publish: %v", err)
		}
	}
	send("saga-ok", 50)
	send("saga-big", 5000)

	got := map[string]string{}
	for len(got) < 2 {
		select {
		case r := <-results:
			got[r[1]] = r[0]
		case <-time.After(30 * time.Second):
			t.Fatalf("timed out, got %v", got)
		}
	}
	if got["saga-ok"] != rabbitmq.EvtPaymentTransactionAuthorized {
		t.Errorf("saga-ok: %s", got["saga-ok"])
	}
	if got["saga-big"] != rabbitmq.EvtPaymentTransactionDeclined {
		t.Errorf("saga-big: %s", got["saga-big"])
	}

	// Void: the authorised payment is voided, a redelivered void is confirmed without change.
	for _, want := range []string{voidResultVoided, voidResultAlreadyVoided} {
		body := map[string]any{"sagaId": "saga-ok", "reason": "SagaTimedOut"}
		if err := pub.Publish(context.Background(), orderExchange, rabbitmq.CmdPaymentVoid, body); err != nil {
			t.Fatalf("publish void: %v", err)
		}
		select {
		case r := <-results:
			if r[0] != rabbitmq.EvtPaymentVoided || r[1] != "saga-ok" || r[2] != want {
				t.Errorf("void answer = %v, want %s for saga-ok", r, want)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("timed out waiting for the void answer %s", want)
		}
	}
}

// The production failure: the broker drops the service's connections while it runs. The mock
// must keep working afterwards: the consumer is rebuilt on the reconnected connection (the
// queue has a consumer again, and a payment command is answered again through the publisher,
// which redials by itself). Runs against a broker this test owns: close_all_connections drops
// every client connection on it.
func TestRun_ResumesConsumingAndPublishingAfterBrokerConnectionLoss(t *testing.T) {
	ctx := context.Background()
	rmq, err := tcrabbit.Run(ctx, "rabbitmq:3-management",
		testcontainers.WithWaitStrategy(wait.ForLog("Server startup complete").WithStartupTimeout(90*time.Second)))
	if err != nil {
		t.Fatalf("cannot start rabbitmq: %v", err)
	}
	t.Cleanup(func() { _ = rmq.Terminate(ctx) })
	url, err := rmq.AmqpURL(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := awaitBroker(url, brokerReadyTimeout); err != nil {
		t.Fatalf("rabbitmq container started but the broker is not ready: %v", err)
	}
	oldDelay := rabbitRetryDelay
	rabbitRetryDelay = 100 * time.Millisecond
	t.Cleanup(func() { rabbitRetryDelay = oldDelay })

	logger, _ := newLogger()
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- run(runCtx, url, logger) }()

	dial := func() *amqp.Connection {
		deadline := time.Now().Add(30 * time.Second)
		for {
			conn, err := amqp.Dial(url)
			if err == nil {
				return conn
			}
			if time.Now().After(deadline) {
				t.Fatalf("cannot dial the broker: %v", err)
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	waitConsumer := func() {
		t.Helper()
		deadline := time.Now().Add(60 * time.Second)
		for {
			conn := dial()
			ch, err := conn.Channel()
			if err != nil {
				t.Fatal(err)
			}
			q, err := ch.QueueDeclarePassive(billingQueue, true, false, false, false, nil)
			_ = conn.Close()
			if err == nil && q.Consumers == 1 {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the billing queue never had a consumer")
			}
			time.Sleep(100 * time.Millisecond)
		}
	}
	// roundTrip sends a payment command and waits for the authorized event the mock publishes.
	roundTrip := func() {
		t.Helper()
		conn := dial()
		defer func() { _ = conn.Close() }()
		ch, err := conn.Channel()
		if err != nil {
			t.Fatal(err)
		}
		q, err := ch.QueueDeclare("", false, true, true, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ch.QueueBind(q.Name, rabbitmq.EvtPaymentTransactionAuthorized, orderExchange, false, nil); err != nil {
			t.Fatal(err)
		}
		events, err := ch.Consume(q.Name, "", true, true, false, false, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ch.PublishWithContext(ctx, orderExchange, rabbitmq.CmdPaymentTransactionAuthorize, false, false,
			amqp.Publishing{ContentType: "application/json", Body: []byte(`{"sagaId":"saga-reconnect","amount":10}`)}); err != nil {
			t.Fatal(err)
		}
		select {
		case d, ok := <-events:
			if !ok || !strings.Contains(string(d.Body), "saga-reconnect") {
				t.Fatalf("unexpected event %q (open %v)", d.Body, ok)
			}
		case <-time.After(60 * time.Second):
			t.Fatal("no authorized event: the mock did not consume or publish")
		}
	}

	waitConsumer()
	roundTrip()

	code, _, err := rmq.Exec(ctx, []string{"rabbitmqctl", "close_all_connections", "test"})
	if err != nil || code != 0 {
		t.Fatalf("close_all_connections: code %d err %v", code, err)
	}

	waitConsumer()
	roundTrip()

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("expected nil, got %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("run did not stop after the context was cancelled")
	}
}

// A bare number is the amount shape pocv sent before it honoured docs/interfaces/billing.json; a
// command still queued in that shape must keep being decided by value.
func TestPaymentHandler_AcceptsLegacyBareAmount(t *testing.T) {
	for amount, want := range map[string]string{`10`: rabbitmq.EvtPaymentTransactionAuthorized, `1000.01`: rabbitmq.EvtPaymentTransactionDeclined} {
		pub := &fakePublisher{}
		logger, _ := newLogger()
		if err := paymentHandler(pub, logger, newLedger())(context.Background(), []byte(`{"sagaId":"s","amount":`+amount+`}`)); err != nil {
			t.Fatalf("amount %s: %v", amount, err)
		}
		if got := pub.published[0].key; got != want {
			t.Errorf("amount %s: published %s, want %s", amount, got, want)
		}
	}
}

func TestPaymentHandler_RejectsMalformedAmount(t *testing.T) {
	pub := &fakePublisher{}
	logger, _ := newLogger()
	for _, amount := range []string{`"ten"`, `{"value":"ten"}`} {
		if err := paymentHandler(pub, logger, newLedger())(context.Background(), []byte(`{"sagaId":"s","amount":`+amount+`}`)); err == nil {
			t.Errorf("amount %s accepted", amount)
		}
	}
	if len(pub.published) != 0 {
		t.Errorf("a malformed command must not be answered: %+v", pub.published)
	}
}

// The replies mock-billing publishes match docs/interfaces/billing.json, and it decodes the
// contract's own command example.
func TestRepliesMatchBillingContract(t *testing.T) {
	cmdSpec, err := contract.Load("billing.json", rabbitmq.CmdPaymentTransactionAuthorize, "payload")
	if err != nil {
		t.Fatal(err)
	}
	cmd := []byte(`{"sagaId":"s-1","amount":{"value":10.5,"currency":"EUR"},"paymentMethodToken":"tok_visa_mock","description":"Checkout of cart c-1"}`)
	if err := contract.Validate(cmdSpec, cmd); err != nil {
		t.Fatalf("test command is not a contract command: %v", err)
	}

	pub := &fakePublisher{}
	logger, _ := newLogger()
	l := newLedger()
	ctx := context.Background()
	if err := paymentHandler(pub, logger, l)(ctx, cmd); err != nil {
		t.Fatal(err)
	}
	if err := paymentHandler(pub, logger, l)(ctx, []byte(`{"sagaId":"s-2","amount":{"value":5000,"currency":"EUR"}}`)); err != nil {
		t.Fatal(err)
	}
	if err := voidHandler(pub, logger, l)(ctx, []byte(`{"sagaId":"s-1","reason":"SagaTimedOut"}`)); err != nil {
		t.Fatal(err)
	}
	if len(pub.published) != 3 {
		t.Fatalf("want authorized, declined and voided replies, got %+v", pub.published)
	}
	for _, p := range pub.published {
		spec, err := contract.Load("billing.json", p.key, "payload")
		if err != nil {
			t.Fatal(err)
		}
		body, _ := json.Marshal(p.body)
		if err := contract.Validate(spec, body); err != nil {
			t.Errorf("%s reply %s violates the contract: %v", p.key, body, err)
		}
	}
}

// A missing, null or negative amount must be declined with a reason, never authorised (zero is a
// legal free cart and is authorised, see TestPaymentHandler_AuthorizesAtOrBelowThreshold).
func TestPaymentHandler_DeclinesMissingOrNegativeAmount(t *testing.T) {
	for _, amount := range []string{`{"value":null,"currency":"EUR"}`, `{"currency":"EUR"}`, `{"value":-5,"currency":"EUR"}`, `-5`, `null`} {
		pub := &fakePublisher{}
		logger, _ := newLogger()
		l := newLedger()
		if err := paymentHandler(pub, logger, l)(context.Background(), []byte(`{"sagaId":"s-9","amount":`+amount+`}`)); err != nil {
			t.Fatalf("amount %s: %v", amount, err)
		}
		if len(pub.published) != 1 || pub.published[0].key != rabbitmq.EvtPaymentTransactionDeclined {
			t.Fatalf("amount %s: want one declined reply, got %+v", amount, pub.published)
		}
		if body := pub.published[0].body.(map[string]string); body["reason"] != "InvalidAmount" || body["transactionId"] != "" {
			t.Errorf("amount %s: unexpected reply %v", amount, body)
		}
		if got := l.void("s-9"); got != voidResultNotAuthorized {
			t.Errorf("amount %s: a declined payment was recorded as authorised (void: %s)", amount, got)
		}
	}
}
