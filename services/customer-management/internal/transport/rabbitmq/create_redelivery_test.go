package rabbitmq

import (
	"tmf/services/customer-management/internal/domain"

	"context"
	"encoding/json"
	"testing"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// recordReplies makes pub accept every reply to "reply" and returns the bodies it received.
func recordReplies(pub *MockPublisher) *[]any {
	var replies []any
	pub.On("Publish", mock.Anything, "", "reply", mock.Anything).Run(func(args mock.Arguments) {
		replies = append(replies, args.Get(3))
	}).Return(nil)
	return &replies
}

func replyID(t *testing.T, reply any) string {
	t.Helper()
	b, err := json.Marshal(reply)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	id, _ := m["id"].(string)
	return id
}

// replyJSON is the wire form of a reply: what the caller actually receives.
func replyJSON(t *testing.T, reply any) map[string]any {
	t.Helper()
	b, err := json.Marshal(reply)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(b, &m))
	return m
}

func countRows(t *testing.T, table string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, sharedDB.Table(table).Count(&n).Error)
	return n
}

// The same id-less delivery handled twice (a redelivery after a lost ack, or a retry) creates one
// row and replies with the same success both times.
func TestHandleOnboardCustomer_RedeliveryWithoutIDIsIdempotent(t *testing.T) {
	resetCustomers(t)
	pub := new(MockPublisher)
	replies := recordReplies(pub)
	h := NewHandlers(sharedRepo, pub, sharedTM, sharedEventPublisher)
	d := amqp.Delivery{
		Body:          []byte(`{"name":"Redelivered Customer","accounts":[{"name":"Main"}]}`),
		ReplyTo:       "reply",
		CorrelationId: "corr-onboard-1",
	}

	require.NoError(t, h.HandleOnboardCustomer(context.Background(), d))
	require.NoError(t, h.HandleOnboardCustomer(context.Background(), d))

	require.Len(t, *replies, 2)
	assert.NotEmpty(t, replyID(t, (*replies)[0]))
	assert.Equal(t, replyID(t, (*replies)[0]), replyID(t, (*replies)[1]), "the redelivery replies with the same customer")
	assert.Equal(t, replyJSON(t, (*replies)[0]), replyJSON(t, (*replies)[1]), "the redelivery reply equals the first reply in shape")
	assert.EqualValues(t, 1, countRows(t, "customers"), "same delivery handled twice yields one row")
}

// A different message (another correlation id) is a different create.
func TestHandleOnboardCustomer_DifferentMessagesCreateDifferentCustomers(t *testing.T) {
	resetCustomers(t)
	h := NewHandlers(sharedRepo, new(MockPublisher), sharedTM, sharedEventPublisher)
	for _, corr := range []string{"corr-a", "corr-b"} {
		require.NoError(t, h.HandleOnboardCustomer(context.Background(),
			amqp.Delivery{Body: []byte(`{"name":"Twin"}`), CorrelationId: corr}))
	}
	assert.EqualValues(t, 2, countRows(t, "customers"))
}

// A redelivery that carries a caller-supplied id keeps conflicting on the primary key.
func TestHandleOnboardCustomer_RedeliveryWithCallerIDStillConflicts(t *testing.T) {
	resetCustomers(t)
	h := NewHandlers(sharedRepo, new(MockPublisher), sharedTM, sharedEventPublisher)
	d := amqp.Delivery{Body: []byte(`{"id":"cust-caller-1","name":"Caller Id"}`), CorrelationId: "corr-caller"}

	require.NoError(t, h.HandleOnboardCustomer(context.Background(), d))
	err := h.HandleOnboardCustomer(context.Background(), d)

	require.Error(t, err)
	code, _ := classifyError(err)
	assert.Equal(t, CodeAlreadyExists, code)
	assert.EqualValues(t, 1, countRows(t, "customers"))
}

func TestHandleLogInteraction_RedeliveryWithoutIDIsIdempotent(t *testing.T) {
	resetCustomers(t)
	ctx := context.Background()
	require.NoError(t, seedCustomer(ctx, &domain.Customer{ID: "cust-redeliver", Name: "C", Status: domain.CustomerStatusActive}))
	pub := new(MockPublisher)
	replies := recordReplies(pub)
	h := NewHandlers(sharedRepo, pub, sharedTM, sharedEventPublisher)
	d := amqp.Delivery{
		Body:          []byte(`{"customerId":"cust-redeliver","channel":"phone","type":"call"}`),
		ReplyTo:       "reply",
		CorrelationId: "corr-interaction-1",
	}

	require.NoError(t, h.HandleLogInteraction(ctx, d))
	require.NoError(t, h.HandleLogInteraction(ctx, d))

	require.Len(t, *replies, 2)
	assert.NotEmpty(t, replyID(t, (*replies)[0]))
	assert.Equal(t, replyJSON(t, (*replies)[0]), replyJSON(t, (*replies)[1]), "the redelivery reply equals the first reply in shape")
	assert.EqualValues(t, 1, countRows(t, "customer_interactions"), "same delivery handled twice yields one row")
}

func TestHandleLogInteraction_RedeliveryWithCallerIDStillConflicts(t *testing.T) {
	resetCustomers(t)
	ctx := context.Background()
	require.NoError(t, seedCustomer(ctx, &domain.Customer{ID: "cust-redeliver", Name: "C", Status: domain.CustomerStatusActive}))
	h := NewHandlers(sharedRepo, new(MockPublisher), sharedTM, sharedEventPublisher)
	d := amqp.Delivery{Body: []byte(`{"id":"int-caller-1","customerId":"cust-redeliver"}`), CorrelationId: "corr-i2"}

	require.NoError(t, h.HandleLogInteraction(ctx, d))
	err := h.HandleLogInteraction(ctx, d)

	require.Error(t, err)
	code, _ := classifyError(err)
	assert.Equal(t, CodeAlreadyExists, code)
}
