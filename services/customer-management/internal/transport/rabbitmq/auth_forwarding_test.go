package rabbitmq

import (
	"context"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

// TestJWTMiddleware_AuthorizationReachesOutgoingAMQPHeaders proves that the
// Authorization value stored by JWTMiddleware is what pkg/rabbitmq forwards on
// outgoing messages (the party check RPC to party-management relies on this).
func TestJWTMiddleware_AuthorizationReachesOutgoingAMQPHeaders(t *testing.T) {
	ch, err := sharedConn.Channel()
	require.NoError(t, err)
	defer func() { _ = ch.Close() }()

	const exchange = "test.auth.forwarding"
	require.NoError(t, ch.ExchangeDeclare(exchange, "topic", false, true, false, false, nil))
	q, err := ch.QueueDeclare("", false, true, true, false, nil)
	require.NoError(t, err)
	require.NoError(t, ch.QueueBind(q.Name, "query.party.get", exchange, false, nil))
	msgs, err := ch.Consume(q.Name, "", true, true, false, false, nil)
	require.NoError(t, err)

	client, err := rabbitmq.NewRPCClient(sharedRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()

	inbound := amqp.Delivery{Headers: amqp.Table{"Authorization": "Bearer forwarded-token"}}
	handler := JWTMiddleware()(func(ctx context.Context, _ amqp.Delivery) error {
		return client.Publish(ctx, exchange, "query.party.get", map[string]string{"id": "p1"})
	})
	require.NoError(t, handler(context.Background(), inbound))

	select {
	case m := <-msgs:
		require.Equal(t, "Bearer forwarded-token", m.Headers[rabbitmq.HeaderAuthorization])
	case <-time.After(5 * time.Second):
		t.Fatal("no message received on the party exchange")
	}
}
