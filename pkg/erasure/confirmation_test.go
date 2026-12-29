package erasure_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
)

type fakePublisher struct {
	rabbitmq.Publisher
	exchange, key string
	body          any
	err           error
	calls         int
	ctx           context.Context
}

func (f *fakePublisher) Publish(ctx context.Context, exchange, key string, body any) error {
	f.ctx = ctx
	f.calls++
	f.exchange, f.key, f.body = exchange, key, body
	return f.err
}

func TestNewConfirmationHoldsTheRefNeverTheID(t *testing.T) {
	keys := testKeys(t)
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.FixedZone("x", 3600))
	c, err := erasure.NewConfirmation(keys, "quote", "customer-1", erasure.OutcomeErased, at, map[string]int64{"quotes": 2})
	require.NoError(t, err)
	assert.Equal(t, keys.CustomerRef("customer-1"), c.CustomerRef)
	assert.Equal(t, time.UTC, c.ErasedAt.Location())

	payload, err := c.Payload()
	require.NoError(t, err)
	assert.NotContains(t, string(payload), "customer-1")
	var got map[string]any
	require.NoError(t, json.Unmarshal(payload, &got))
	assert.Equal(t, map[string]any{
		"customerRef": keys.CustomerRef("customer-1"), "service": "quote", "outcome": "erased",
		"erasedAt": "2026-12-28T09:00:00Z", "counts": map[string]any{"quotes": float64(2)},
	}, got)
}

func TestNewConfirmationOmitsEmptyCounts(t *testing.T) {
	c, err := erasure.NewConfirmation(testKeys(t), "quote", "c", erasure.OutcomeNothingFound, time.Now(), nil)
	require.NoError(t, err)
	payload, err := c.Payload()
	require.NoError(t, err)
	assert.NotContains(t, string(payload), "counts")
}

func TestConfirmationValidation(t *testing.T) {
	keys := testKeys(t)
	_, err := erasure.NewConfirmation(keys, "quote", " ", erasure.OutcomeErased, time.Now(), nil)
	assert.ErrorIs(t, err, erasure.ErrInvalidCustomerID)
	_, err = erasure.NewConfirmation(keys, " ", "c", erasure.OutcomeErased, time.Now(), nil)
	assert.ErrorContains(t, err, "service is blank")
	_, err = erasure.NewConfirmation(keys, "quote", "c", "gone", time.Now(), nil)
	assert.ErrorContains(t, err, `outcome "gone"`)
	_, err = erasure.NewConfirmation(keys, "quote", "c", erasure.OutcomeRetained, time.Time{}, nil)
	assert.ErrorContains(t, err, "erasedAt is zero")

	for _, o := range []erasure.Outcome{erasure.OutcomeErased, erasure.OutcomeNothingFound, erasure.OutcomeRetained} {
		_, err = erasure.NewConfirmation(keys, "quote", "c", o, time.Now(), nil)
		assert.NoError(t, err, string(o))
	}

	bad := erasure.Confirmation{CustomerRef: "customer-1", Service: "quote", Outcome: erasure.OutcomeErased, ErasedAt: time.Now()}
	assert.ErrorContains(t, bad.Validate(), "customerRef is not a hex HMAC", "a clear id is refused as a ref")
	_, err = bad.Payload()
	assert.Error(t, err)
}

func TestConfirmationPublisherPublishesToPrivacyEvents(t *testing.T) {
	pub := &fakePublisher{}
	c, err := erasure.NewConfirmation(testKeys(t), "quote", "customer-1", erasure.OutcomeErased, time.Now(), nil)
	require.NoError(t, err)

	require.NoError(t, erasure.NewConfirmationPublisher(pub).Publish(context.Background(), c))
	assert.Equal(t, "privacy.events", pub.exchange)
	assert.Equal(t, "evt.privacy.customer.erased", pub.key)
	assert.Equal(t, c, pub.body)

	pub.err = errors.New("nacked")
	assert.ErrorIs(t, erasure.NewConfirmationPublisher(pub).Publish(context.Background(), c), pub.err)
}

func TestConfirmationPublisherRefusesAnInvalidConfirmation(t *testing.T) {
	pub := &fakePublisher{}
	err := erasure.NewConfirmationPublisher(pub).Publish(context.Background(), erasure.Confirmation{})
	assert.Error(t, err)
	assert.Zero(t, pub.calls)
}

// The confirmation never carries the acting identity: the kit strips it, so a service cannot leak
// it through pkg/rabbitmq (injectContextHeaders turns these context values into AMQP headers).

func TestConfirmationPublisherStripsTheIdentityFromTheContext(t *testing.T) {
	pub := &fakePublisher{}
	c, err := erasure.NewConfirmation(testKeys(t), "quote", "customer-1", erasure.OutcomeErased, time.Now(), nil)
	require.NoError(t, err)

	ctx := context.Background()
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, "customer-1")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderUserID), "customer-1")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, "customer-1")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderUser), "customer-1")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), "Bearer secret")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")
	require.NoError(t, erasure.NewConfirmationPublisher(pub).Publish(ctx, c))

	for name, k := range map[string]any{
		"typed user id": rabbitmq.ContextKeyUserID, "X-User-ID": rabbitmq.Key(rabbitmq.HeaderUserID),
		"typed user": rabbitmq.ContextKeyUser, "user": rabbitmq.Key(rabbitmq.HeaderUser),
		"Authorization": rabbitmq.Key(rabbitmq.HeaderAuthorization),
	} {
		v, _ := pub.ctx.Value(k).(string)
		assert.Empty(t, v, name)
	}
	assert.Equal(t, "corr-1", pub.ctx.Value(rabbitmq.ContextKeyCorrelationID), "the correlation id is kept")
}
