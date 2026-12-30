package main

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	prabbit "tmf/pkg/rabbitmq"
)

// fakePublisher fails the exchange declaration.
type fakePublisher struct{ declareErr error }

func (p *fakePublisher) Publish(context.Context, string, string, any) error { return nil }
func (p *fakePublisher) PublishToQueue(context.Context, string, string, any) error {
	return nil
}
func (p *fakePublisher) DeclareTopicExchange(string, bool, bool, bool, bool) error {
	return p.declareErr
}
func (p *fakePublisher) Close() error { return nil }

func TestRun_SagaPaymentSetupFailures(t *testing.T) {
	t.Run("publisher", func(t *testing.T) {
		orig := newPublisher
		newPublisher = func(string) (prabbit.Publisher, error) { return nil, errors.New("no publisher") }
		defer func() { newPublisher = orig }()
		err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "nopub")}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create publisher")
	})
	t.Run("exchange", func(t *testing.T) {
		orig := newPublisher
		newPublisher = func(string) (prabbit.Publisher, error) {
			return &fakePublisher{declareErr: errors.New("declare refused")}, nil
		}
		defer func() { newPublisher = orig }()
		err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "noexchange")}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to declare exchange ex.domain.order")
	})
	t.Run("saga consumer", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, ex, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == sagaPaymentQueue {
				return nil, errors.New("channel refused")
			}
			return orig(conn, ex, queue, opts...)
		}
		defer func() { newConsumerFunc = orig }()
		err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "nosagaconsumer")}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "failed to create consumer q.account.payment.saga")
	})
	t.Run("saga subscribe", func(t *testing.T) {
		orig := newConsumerFunc
		newConsumerFunc = func(conn *amqp.Connection, ex, queue string, opts ...prabbit.ConsumerOption) (prabbit.Consumer, error) {
			if queue == sagaPaymentQueue {
				return fakeConsumer{}, nil
			}
			return orig(conn, ex, queue, opts...)
		}
		defer func() { newConsumerFunc = orig }()
		err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "nosagasubscribe")}))
		require.Error(t, err)
		// The keys are subscribed in map order, so whichever is first is the one that fails.
		assert.Regexp(t, `failed to subscribe q\.account\.payment\.saga to (cmd\.payment\.transaction\.authorize|cmd\.payment\.void|evt\.order\.management\.cancelled): bind refused`, err.Error())
	})
}

// sagaClient drives the saga's payment contract over the broker: it publishes commands to
// ex.domain.order and collects the replies for the sagas it names.
type sagaClient struct {
	t       *testing.T
	ch      *amqp.Channel
	replies <-chan amqp.Delivery
}

func newSagaClient(t *testing.T) *sagaClient {
	t.Helper()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("ex.domain.order", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, "evt.payment.#", "ex.domain.order", false, nil))
	replies, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)
	return &sagaClient{t: t, ch: ch, replies: replies}
}

func (c *sagaClient) send(key string, body map[string]any) {
	c.t.Helper()
	raw, err := json.Marshal(body)
	require.NoError(c.t, err)
	require.NoError(c.t, c.ch.PublishWithContext(context.Background(), "ex.domain.order", key, false, false,
		amqp.Publishing{ContentType: "application/json", Body: raw}))
}

type reply struct {
	key  string
	body map[string]string
}

// next waits for the next reply about sagaID.
func (c *sagaClient) next(sagaID string) reply {
	c.t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case d := <-c.replies:
			var body map[string]string
			require.NoError(c.t, json.Unmarshal(d.Body, &body))
			if body["sagaId"] == sagaID {
				return reply{d.RoutingKey, body}
			}
		case <-timeout:
			c.t.Fatalf("no reply for saga %s", sagaID)
		}
	}
}

func authorizeCmd(sagaID, customer string, value any) map[string]any {
	return map[string]any{
		"sagaId": sagaID, "customerId": customer, "paymentMethodToken": "tok_visa_mock", "description": "Checkout of cart c1",
		"amount": map[string]any{"value": value, "currency": "EUR"},
	}
}

// TestRun_TheSagaPaymentStepEndToEnd drives the real wiring through the broker as the checkout
// saga does: an authorisation captures a payment against the customer's billing account (keyed by
// the saga id) and is answered authorized; a decline, a missing account, an invalid amount and a
// free cart are answered per docs/interfaces/billing.json; a void gives the money back and is
// idempotent; an authorisation that arrives after the void is declined and captures nothing.
func TestRun_TheSagaPaymentStepEndToEnd(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "sagae2e")})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + port()
	c := newSagaClient(t)

	// The saga queue is provisioned by the consumer asynchronously: a command published before it
	// is bound is dropped, so a probe (declined: no such customer) is repeated until answered.
	probe := uuid.NewString()
	require.Eventually(t, func() bool {
		c.send("cmd.payment.transaction.authorize", authorizeCmd(probe, "nobody", 10))
		select {
		case d := <-c.replies:
			return d.RoutingKey == "evt.payment.transaction.declined"
		case <-time.After(300 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 50*time.Millisecond)

	customer := "cust-" + uuid.NewString()
	code, _, acc := call(t, http.MethodPost, base+"/tmf-api/accountManagement/v4/billingAccount", `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, code)
	accountID := acc["id"].(string)
	payments := func() []map[string]any {
		resp, err := http.Get(base + "/tmf-api/paymentManagement/v4/payment?account.id=" + accountID)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		return out
	}

	// Approved: captured under the saga id, answered authorized, and a redelivery changes nothing.
	approved := uuid.NewString()
	c.send("cmd.payment.transaction.authorize", authorizeCmd(approved, customer, 36.3))
	first := c.next(approved)
	assert.Equal(t, "evt.payment.transaction.authorized", first.key)
	assert.NotEmpty(t, first.body["transactionId"])
	c.send("cmd.payment.transaction.authorize", authorizeCmd(approved, customer, 36.3))
	again := c.next(approved)
	assert.Equal(t, first, again, "a redelivered command gets the same answer")
	got := payments()
	require.Len(t, got, 1, "and captures nothing more")
	assert.Equal(t, "done", got[0]["status"])
	assert.EqualValues(t, 36.3, got[0]["amount"].(map[string]any)["value"])

	// Declined by the gateway (above 1000), with the reason the saga logs.
	big := uuid.NewString()
	c.send("cmd.payment.transaction.authorize", authorizeCmd(big, customer, 1000.01))
	r := c.next(big)
	assert.Equal(t, "evt.payment.transaction.declined", r.key)
	assert.Equal(t, "AmountAboveThreshold", r.body["reason"])

	// No billing account, no customer, an invalid amount.
	for name, tc := range map[string]struct {
		cmd    map[string]any
		reason string
	}{
		"no account":     {authorizeCmd("", "cust-"+uuid.NewString(), 10), "BillingAccountNotFound"},
		"no customer":    {authorizeCmd("", "", 10), "BillingAccountNotFound"},
		"negative":       {authorizeCmd("", customer, -1), "InvalidAmount"},
		"missing amount": {map[string]any{"customerId": customer}, "InvalidAmount"},
	} {
		id := uuid.NewString()
		tc.cmd["sagaId"] = id
		c.send("cmd.payment.transaction.authorize", tc.cmd)
		r := c.next(id)
		assert.Equal(t, "evt.payment.transaction.declined", r.key, name)
		assert.Equal(t, tc.reason, r.body["reason"], name)
	}

	// A free cart is authorised without a capture.
	free := uuid.NewString()
	c.send("cmd.payment.transaction.authorize", authorizeCmd(free, customer, 0))
	r = c.next(free)
	assert.Equal(t, "evt.payment.transaction.authorized", r.key)
	assert.Equal(t, "free-"+free, r.body["transactionId"])

	// Void: gives the captured payment back once; a repeat is answered already_voided.
	c.send("cmd.payment.void", map[string]any{"sagaId": approved, "reason": "SagaTimedOut"})
	r = c.next(approved)
	assert.Equal(t, reply{"evt.payment.voided", map[string]string{"sagaId": approved, "result": "voided"}}, r)
	c.send("cmd.payment.void", map[string]any{"sagaId": approved, "reason": "SagaTimedOut"})
	assert.Equal(t, "already_voided", c.next(approved).body["result"])
	statuses := map[string]int{}
	for _, p := range payments() {
		statuses[p["status"].(string)]++
	}
	assert.Equal(t, map[string]int{"voided": 1, "declined": 1}, statuses)

	// A void for a saga that never authorised is not_authorized, and the authorisation that lands
	// after it must not capture money: it is declined SagaVoided and no payment appears.
	late := uuid.NewString()
	c.send("cmd.payment.void", map[string]any{"sagaId": late, "reason": "SagaTimedOut"})
	assert.Equal(t, "not_authorized", c.next(late).body["result"])
	c.send("cmd.payment.transaction.authorize", authorizeCmd(late, customer, 20))
	r = c.next(late)
	assert.Equal(t, "evt.payment.transaction.declined", r.key)
	assert.Equal(t, "SagaVoided", r.body["reason"])
	assert.Len(t, payments(), 2, "nothing was captured for the voided saga")

	// A command that cannot be answered is dead-lettered and the commands behind it still work.
	require.NoError(t, c.ch.PublishWithContext(context.Background(), "ex.domain.order", "cmd.payment.void", false, false,
		amqp.Publishing{ContentType: "application/json", Body: []byte("not json")}))
	after := uuid.NewString()
	c.send("cmd.payment.void", map[string]any{"sagaId": after})
	assert.Equal(t, "not_authorized", c.next(after).body["result"])
	assertDeadLettered(t, "q.account.payment.saga.dlq")
}

// nextAny waits for the next reply about sagaID with its body undecoded into strings (the refund
// event carries a nested amount).
func (c *sagaClient) nextAny(sagaID string) (string, map[string]any) {
	c.t.Helper()
	timeout := time.After(30 * time.Second)
	for {
		select {
		case d := <-c.replies:
			var body map[string]any
			require.NoError(c.t, json.Unmarshal(d.Body, &body))
			if body["sagaId"] == sagaID {
				return d.RoutingKey, body
			}
		case <-timeout:
			c.t.Fatalf("no reply for saga %s", sagaID)
		}
	}
}

func cancelledEvt(sagaID, orderID, result string) map[string]any {
	return map[string]any{"sagaId": sagaID, "orderId": orderID, "customerId": "c", "result": result, "reason": "changed my mind"}
}

// TestRun_ACancelledOrderIsRefundedEndToEnd drives evt.order.management.cancelled through the broker
// into the real wiring: the captured payment is refunded once and evt.payment.refunded is published,
// a redelivery is answered again without a second refund, the saga's own compensation afterwards
// gives nothing back twice, a cancel before the capture leaves no money captured, and a result that
// is not a cancel moves nothing.
func TestRun_ACancelledOrderIsRefundedEndToEnd(t *testing.T) {
	port := boundPort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- run(ctx, envWith(map[string]string{"DB_URL": newDatabase(t, "cancele2e")})) }()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	base := "http://127.0.0.1:" + port()
	c := newSagaClient(t)

	// The queue is bound asynchronously: probe with a cancel of an unknown saga until it is answered.
	probe := uuid.NewString()
	require.Eventually(t, func() bool {
		c.send("evt.order.management.cancelled", cancelledEvt(probe, "o-probe", "cancelled"))
		select {
		case d := <-c.replies:
			return d.RoutingKey == "evt.payment.voided"
		case <-time.After(300 * time.Millisecond):
			return false
		}
	}, 30*time.Second, 50*time.Millisecond)

	customer := "cust-" + uuid.NewString()
	code, _, acc := call(t, http.MethodPost, base+"/tmf-api/accountManagement/v4/billingAccount", `{"relatedParty":[{"id":"`+customer+`","role":"customer"}]}`)
	require.Equal(t, http.StatusCreated, code)
	accountID := acc["id"].(string)
	statusOf := func() []string {
		resp, err := http.Get(base + "/tmf-api/paymentManagement/v4/payment?account.id=" + accountID)
		require.NoError(t, err)
		defer func() { _ = resp.Body.Close() }()
		var out []map[string]any
		require.NoError(t, json.NewDecoder(resp.Body).Decode(&out))
		var s []string
		for _, p := range out {
			s = append(s, p["status"].(string))
		}
		return s
	}

	paid := uuid.NewString()
	c.send("cmd.payment.transaction.authorize", authorizeCmd(paid, customer, 36.3))
	assert.Equal(t, "evt.payment.transaction.authorized", c.next(paid).key)
	assert.Equal(t, []string{"done"}, statusOf())

	// A result that is not a cancel moves nothing; the cancel refunds in full.
	c.send("evt.order.management.cancelled", cancelledEvt(paid, "o-1", "not_found"))
	c.send("evt.order.management.cancelled", cancelledEvt(paid, "o-1", "cancelled"))
	key, body := c.nextAny(paid)
	assert.Equal(t, "evt.payment.refunded", key, "the not_found answer produced nothing: the first reply is the refund")
	assert.Equal(t, "refunded", body["result"])
	assert.Equal(t, "o-1", body["orderId"])
	assert.Equal(t, map[string]any{"value": "36.30", "currency": "EUR"}, body["amount"])
	assert.Regexp(t, `^mock-refund-[0-9a-f]{16}$`, body["reference"])
	assert.NotEmpty(t, body["paymentId"])
	assert.Equal(t, []string{"refunded"}, statusOf())

	// A redelivery (and the repeat the order service queues for an already cancelled order) is
	// answered again, with the same refund, and refunds nothing more.
	c.send("evt.order.management.cancelled", cancelledEvt(paid, "o-1", "already_cancelled"))
	key, again := c.nextAny(paid)
	assert.Equal(t, "evt.payment.refunded", key)
	assert.Equal(t, "already_refunded", again["result"])
	assert.Equal(t, body["reference"], again["reference"])
	assert.Equal(t, body["paymentId"], again["paymentId"])

	// The saga's compensation after the cancel finds the money already back.
	c.send("cmd.payment.void", map[string]any{"sagaId": paid, "reason": "SagaTimedOut"})
	r := c.next(paid)
	assert.Equal(t, reply{"evt.payment.voided", map[string]string{"sagaId": paid, "result": "already_voided"}}, r)
	assert.Equal(t, []string{"refunded"}, statusOf())

	// The cancel overtakes the capture: nothing to give back, and the late capture is declined.
	early := uuid.NewString()
	c.send("evt.order.management.cancelled", cancelledEvt(early, "o-2", "cancelled"))
	assert.Equal(t, reply{"evt.payment.voided", map[string]string{"sagaId": early, "result": "not_authorized"}}, c.next(early))
	c.send("cmd.payment.transaction.authorize", authorizeCmd(early, customer, 20))
	r = c.next(early)
	assert.Equal(t, "evt.payment.transaction.declined", r.key)
	assert.Equal(t, "SagaVoided", r.body["reason"])
	assert.Equal(t, []string{"refunded"}, statusOf(), "no payment for the cancelled order")
}
