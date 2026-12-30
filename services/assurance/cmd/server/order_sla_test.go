package main

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/google/uuid"
)

// startCustomerManagement answers query.customer.get on customer.events the way Customer
// Management's pricing-summary RPC handler does, from the prefix of the customer id: "org-" is an
// Organization, "cust-" an Individual, "robot-" has another party type and any other customer is
// unknown (a NOT_FOUND error reply).
func startCustomerManagement(t *testing.T) {
	t.Helper()
	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare("customer.events", "topic", true, false, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, "query.customer.get", "customer.events", false, nil))
	deliveries, err := ch.Consume(q.Name, "", true, false, false, false, nil)
	require.NoError(t, err)
	go func() {
		for d := range deliveries {
			var req struct {
				CustomerID string `json:"customerId"`
			}
			_ = json.Unmarshal(d.Body, &req)
			reply := map[string]any{"id": req.CustomerID, "status": "Active"}
			switch {
			case strings.HasPrefix(req.CustomerID, "org-"):
				reply["partyType"] = "Organization"
			case strings.HasPrefix(req.CustomerID, "cust-"):
				reply["partyType"] = "Individual"
			case strings.HasPrefix(req.CustomerID, "robot-"):
				reply["partyType"] = "Robot"
			default:
				reply = map[string]any{"error": "customer not found", "code": "NOT_FOUND"}
			}
			body, _ := json.Marshal(reply)
			_ = ch.PublishWithContext(context.Background(), "", d.ReplyTo, false, false,
				amqp.Publishing{ContentType: "application/json", CorrelationId: d.CorrelationId, Body: body})
		}
	}()
}

func TestRun_InvalidOrderSLAConfiguration(t *testing.T) {
	err := run(context.Background(), envWith(map[string]string{"ASSURANCE_ORDER_SLA_RULES": "96h"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ASSURANCE_ORDER_SLA_RULES")
}

func TestNewRPCClient_FailsWhenTheBrokerIsUnreachable(t *testing.T) {
	c, err := newRPCClient("amqp://nobody:nobody@127.0.0.1:1/")
	assert.Error(t, err)
	assert.Nil(t, c, "an error is not wrapped in a non-nil interface")
}

func TestRun_CustomerLookupClientFailsToStart(t *testing.T) {
	orig := newRPCClient
	newRPCClient = func(string) (rpcClient, error) { return nil, errors.New("rpc refused") }
	defer func() { newRPCClient = orig }()

	err := run(context.Background(), envWith(map[string]string{"DB_URL": newDatabase(t, "assurance_rpc")}))

	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to connect to RabbitMQ")
}

// TestRun_OrderSLABreachEndToEnd runs the order clock for real through the broker with a 2s rule:
// a B2B order left unfulfilled breaches once and evt.order.sla.breached is published once; a B2C
// order, a fulfilled B2B order and a cancelled one never breach; an order whose customer cannot be
// classified is dead-lettered and starts no clock.
func TestRun_OrderSLABreachEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "assurance_order_sla")
	purgeSharedQueues(t)
	startCustomerManagement(t)
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{
			"DB_URL": dbURL, "HTTP_PORT": testProbePort,
			"ASSURANCE_ORDER_SLA_RULES": "*=2s", "ASSURANCE_SLA_INTERVAL": "100ms",
		}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	probePort()

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.NoError(t, ch.ExchangeDeclare("ex.domain.assurance", "topic", true, false, false, false, nil))
	evq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(evq.Name, "evt.order.sla.breached", "ex.domain.assurance", false, nil))
	events, err := ch.Consume(evq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	created := func(orderID, customer string) []byte {
		raw, err := json.Marshal(map[string]any{"sagaId": uuid.NewString(), "orderId": orderID, "customerId": customer})
		require.NoError(t, err)
		return raw
	}
	fulfilment := func(orderID, state string) []byte {
		raw, err := json.Marshal(map[string]any{"orderId": orderID, "fulfilmentState": state})
		require.NoError(t, err)
		return raw
	}
	open, b2c, fulfilled, cancelled := uuid.NewString(), uuid.NewString(), uuid.NewString(), uuid.NewString()
	// Not due for two seconds: the fulfilment and the cancel come in time, in the first
	// instants, while the clocks of the others still run.
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.created", created(open, "org-1"))
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.created", created(b2c, "cust-1"))
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.created", created(fulfilled, "org-2"))
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.created", created(cancelled, "org-3"))
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.created", created(uuid.NewString(), "ghost-1"))
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.fulfilment.changed", fulfilment(open, "failed"))
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.fulfilment.changed", fulfilment(fulfilled, "completed"))
	cancel1, err := json.Marshal(map[string]any{"sagaId": uuid.NewString(), "orderId": cancelled, "result": "cancelled"})
	require.NoError(t, err)
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.cancelled", cancel1)

	select {
	case d := <-events:
		var body struct {
			OrderSLA map[string]any `json:"orderSla"`
		}
		require.NoError(t, json.Unmarshal(d.Body, &body))
		assert.Equal(t, open, body.OrderSLA["orderId"], "only the open B2B order breaches (a failed service order is fallout, not the end)")
		assert.Equal(t, "org-1", body.OrderSLA["customerId"])
		assert.NotEmpty(t, body.OrderSLA["slaBreachDate"])
	case <-time.After(30 * time.Second):
		t.Fatal("no breach event within 30s")
	}
	select {
	case d := <-events:
		t.Fatalf("unexpected second breach event %s", d.Body)
	case <-time.After(3 * time.Second):
	}

	dlq, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = dlq.Close() }()
	require.Eventually(t, func() bool {
		q, err := dlq.QueueDeclarePassive(orderSLAQueue+".dlq", true, false, false, false, nil)
		return err == nil && q.Messages == 1
	}, 30*time.Second, 100*time.Millisecond, "the order of the unknown customer is dead-lettered")
}

// TestRun_OrderSLAFollowUpsEndToEnd: a held order approved by the credit review starts its clock
// (evt.order.management.reviewed, which carries the customer), and an order cancelled before its
// created event is processed gets no clock from that event, so it never breaches falsely.
func TestRun_OrderSLAFollowUpsEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "assurance_order_sla_followups")
	purgeSharedQueues(t)
	startCustomerManagement(t)
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, envWith(map[string]string{
			"DB_URL": dbURL, "HTTP_PORT": testProbePort,
			"ASSURANCE_ORDER_SLA_RULES": "*=2s", "ASSURANCE_SLA_INTERVAL": "100ms",
		}))
	}()
	defer func() {
		cancel()
		require.NoError(t, <-done)
	}()
	probePort()

	conn, err := amqp.Dial(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()
	require.NoError(t, ch.ExchangeDeclare("ex.domain.assurance", "topic", true, false, false, false, nil))
	evq, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(evq.Name, "evt.order.sla.breached", "ex.domain.assurance", false, nil))
	events, err := ch.Consume(evq.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	body := func(m map[string]any) []byte {
		raw, err := json.Marshal(m)
		require.NoError(t, err)
		return raw
	}
	released, rejected, early := uuid.NewString(), uuid.NewString(), uuid.NewString()
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.reviewed", body(map[string]any{
		"sagaId": uuid.NewString(), "orderId": rejected, "customerId": "org-1", "decision": "rejected", "result": "applied"}))
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.reviewed", body(map[string]any{
		"sagaId": uuid.NewString(), "orderId": released, "customerId": "org-2", "decision": "approved", "result": "applied"}))
	// the cancel overtakes the created event of the same order
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.cancelled", body(map[string]any{
		"sagaId": uuid.NewString(), "orderId": early, "result": "cancelled"}))
	publishRouted(t, conn, "ex.domain.order", "evt.order.management.created", body(map[string]any{
		"sagaId": uuid.NewString(), "orderId": early, "customerId": "org-3"}))

	select {
	case d := <-events:
		var evt struct {
			OrderSLA map[string]any `json:"orderSla"`
		}
		require.NoError(t, json.Unmarshal(d.Body, &evt))
		assert.Equal(t, released, evt.OrderSLA["orderId"], "the approved held order has a clock; the rejected and the already cancelled ones do not")
	case <-time.After(30 * time.Second):
		t.Fatal("no breach event within 30s")
	}
	select {
	case d := <-events:
		t.Fatalf("unexpected second breach event %s", d.Body)
	case <-time.After(3 * time.Second):
	}
}
