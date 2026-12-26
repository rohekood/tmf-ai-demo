package customer_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/adapter/customer"
	"tmf/services/customer-engagement/internal/core/domain"
)

type fakeRequester struct {
	reply    string
	err      error
	exchange string
	key      string
	payload  any
	deadline bool
}

func (f *fakeRequester) RequestToExchange(ctx context.Context, exchange, key string, payload any) ([]byte, error) {
	f.exchange, f.key, f.payload = exchange, key, payload
	_, f.deadline = ctx.Deadline()
	return []byte(f.reply), f.err
}

func TestPartyType_AsksCustomerManagement(t *testing.T) {
	r := &fakeRequester{reply: `{"id":"c1","tier":"Gold","segment":"Consumer","status":"Active","partyType":"Organization"}`}
	got, err := customer.New(r).PartyType(context.Background(), "c1")
	require.NoError(t, err)
	assert.Equal(t, "Organization", got)
	assert.Equal(t, "customer.events", r.exchange)
	assert.Equal(t, "query.customer.get", r.key)
	assert.Equal(t, map[string]string{"customerId": "c1"}, r.payload)
	assert.True(t, r.deadline, "a lookup is bounded")
	assert.Equal(t, 5*time.Second, customer.Timeout)
}

func TestPartyType_ACustomerWithoutOneIsAnEmptyAnswerNotAnError(t *testing.T) {
	got, err := customer.New(&fakeRequester{reply: " {\"id\":\"c1\"}\n"}).PartyType(context.Background(), "c1")
	require.NoError(t, err)
	assert.Empty(t, got, "an old Customer Management does not send partyType: the use case refuses to guess")
}

func TestPartyType_Failures(t *testing.T) {
	_, err := customer.New(&fakeRequester{reply: `{"error":"customer not found","code":"NOT_FOUND"}`}).PartyType(context.Background(), "x")
	assert.ErrorIs(t, err, domain.ErrNotFound, "an unknown customer")

	for name, r := range map[string]*fakeRequester{
		"no answer":         {err: errors.New("timeout")},
		"unreadable":        {reply: `<html>`},
		"another error":     {reply: `{"error":"boom for jane@example.com","code":"INTERNAL"}`},
		"error without one": {reply: `{"error":"x"}`},
	} {
		_, err := customer.New(r).PartyType(context.Background(), "x")
		require.ErrorIs(t, err, customer.ErrLookup, name)
		assert.NotErrorIs(t, err, domain.ErrNotFound, name)
		assert.NotContains(t, err.Error(), "jane@example.com", "the other service's text is not carried")
	}
}
