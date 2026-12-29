package erasure_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/pkg/rabbitmq/topologytest"
)

// The confirmation queue is owned by customer-management, which consumes it through pkg/rabbitmq:
// its queue, dead-letter exchange, DLQ and bindings must be provisioned in definitions.json.
func TestDefinitionsProvisionTheConfirmationTopology(t *testing.T) {
	topologytest.AssertDefinitions(t, erasure.ConfirmationQueue)
	assert.Equal(t, []string{erasure.ConfirmationQueue},
		topologytest.Routes(t, erasure.ConfirmationExchange, erasure.ConfirmationRoutingKey),
		"the confirmation reaches customer-management's queue and nothing else")
	assert.Empty(t, topologytest.Routes(t, erasure.ConfirmationExchange, "evt.privacy.something.else"))
	assert.Empty(t, topologytest.Routes(t, "customer.events", erasure.ConfirmationRoutingKey),
		"the confirmation is not on the customer event exchange")

	raw, err := os.ReadFile(filepath.Join("..", "..", "scripts", "rabbitmq", "definitions.json"))
	require.NoError(t, err)
	var defs struct {
		Exchanges []struct {
			Name    string `json:"name"`
			Type    string `json:"type"`
			Durable bool   `json:"durable"`
		} `json:"exchanges"`
	}
	require.NoError(t, json.Unmarshal(raw, &defs))
	found := false
	for _, x := range defs.Exchanges {
		if x.Name == erasure.ConfirmationExchange {
			found = true
			assert.Equal(t, "topic", x.Type)
			assert.True(t, x.Durable)
		}
	}
	assert.True(t, found, "exchange %s is in definitions.json", erasure.ConfirmationExchange)
}

// The publisher against a real broker: bound, the confirmation arrives with its body; with no queue
// bound the mandatory publish fails instead of dropping the confirmation.
func TestConfirmationPublisherAgainstARealBroker(t *testing.T) {
	url := rabbitURL(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	require.NoError(t, ch.ExchangeDeclare(erasure.ConfirmationExchange, "topic", true, false, false, false, nil))

	pub, err := rabbitmq.NewPublisher(url)
	require.NoError(t, err)
	defer func() { _ = pub.Close() }()
	cp := erasure.NewConfirmationPublisher(pub)
	c, err := erasure.NewConfirmation(testKeys(t), "quote", "customer-1", erasure.OutcomeErased, time.Now(), map[string]int64{"quotes": 1})
	require.NoError(t, err)

	assert.ErrorIs(t, cp.Publish(ctx, c), rabbitmq.ErrUnroutable, "no queue bound: not silently dropped")

	_, err = ch.QueueDeclare(erasure.ConfirmationQueue, true, false, false, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(erasure.ConfirmationQueue, erasure.ConfirmationRoutingKey, erasure.ConfirmationExchange, false, nil))
	require.NoError(t, cp.Publish(ctx, c))

	var msg amqp.Delivery
	require.Eventually(t, func() bool {
		var ok bool
		msg, ok, err = ch.Get(erasure.ConfirmationQueue, true)
		return err == nil && ok
	}, 10*time.Second, 50*time.Millisecond)
	var got erasure.Confirmation
	require.NoError(t, json.Unmarshal(msg.Body, &got))
	assert.Equal(t, c.CustomerRef, got.CustomerRef)
	assert.Equal(t, erasure.OutcomeErased, got.Outcome)
	assert.NotContains(t, string(msg.Body), "customer-1")

	// A caller's context that holds the acting user and bearer token: none of it reaches a header.
	idCtx := context.WithValue(ctx, rabbitmq.ContextKeyUserID, "customer-1")
	idCtx = context.WithValue(idCtx, rabbitmq.ContextKeyUser, "customer-1")
	idCtx = context.WithValue(idCtx, rabbitmq.Key(rabbitmq.HeaderUserID), "customer-1")
	idCtx = context.WithValue(idCtx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer secret")
	idCtx = context.WithValue(idCtx, rabbitmq.ContextKeyCorrelationID, "corr-1")
	require.NoError(t, cp.Publish(idCtx, c))
	require.Eventually(t, func() bool {
		var ok bool
		msg, ok, err = ch.Get(erasure.ConfirmationQueue, true)
		return err == nil && ok
	}, 10*time.Second, 50*time.Millisecond)
	for _, h := range []string{rabbitmq.HeaderUserID, rabbitmq.HeaderUser, rabbitmq.HeaderAuthorization} {
		assert.NotContains(t, msg.Headers, h)
	}
	assert.Equal(t, "corr-1", msg.Headers[rabbitmq.HeaderCorrelationID], "the correlation id is kept")
	assert.NotContains(t, headersText(msg.Headers), "customer-1")
}

func headersText(h amqp.Table) string {
	b, _ := json.Marshal(h)
	return string(b)
}

// Handler wired to a real consumer: a malformed body is dead-lettered without a retry.
func TestHandlerDeadLettersAMalformedBodyOnARealBroker(t *testing.T) {
	url := rabbitURL(t)
	conn, err := amqp.Dial(url)
	require.NoError(t, err)
	defer func() { _ = conn.Close() }()
	ch, err := conn.Channel()
	require.NoError(t, err)
	const ex, q = "customer.events.kit", "q.kit.customer.erasure"
	require.NoError(t, ch.ExchangeDeclare(ex, "topic", true, false, false, false, nil))

	calls := make(chan string, 8)
	c, err := rabbitmq.NewConsumer(url, ex, q, rabbitmq.WithRetryBackoff(10*time.Millisecond))
	require.NoError(t, err)
	defer func() { _ = c.Close() }()
	require.NoError(t, c.Subscribe("evt.customer.deleted", erasure.Handler(func(_ context.Context, id string) error {
		calls <- id
		return nil
	})))

	publish := func(body string) {
		require.NoError(t, ch.PublishWithContext(context.Background(), ex, "evt.customer.deleted", false, false,
			amqp.Publishing{ContentType: "application/json", Body: []byte(body)}))
	}
	publish(`{"id": 12}`)
	publish(`{"id": "customer-1"}`)

	select {
	case id := <-calls:
		assert.Equal(t, "customer-1", id, "the malformed message never reached the erase")
	case <-time.After(15 * time.Second):
		t.Fatal("no erase ran")
	}
	require.Eventually(t, func() bool {
		info, err := ch.QueueDeclarePassive(q+".dlq", true, false, false, false, nil)
		return err == nil && info.Messages == 1
	}, 10*time.Second, 100*time.Millisecond, "the malformed body is in the DLQ")
}
