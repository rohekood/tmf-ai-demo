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

type clock struct{ now time.Time }

func (c *clock) Now() time.Time { return c.now }

type countingRequester struct {
	calls int
	err   error
	reply string
}

func (f *countingRequester) RequestToExchange(context.Context, string, string, any) ([]byte, error) {
	f.calls++
	return []byte(f.reply), f.err
}

func TestBreaker_OpensAfterConsecutiveFailuresAndFailsFast(t *testing.T) {
	r := &countingRequester{err: errors.New("timeout")}
	clk := &clock{now: time.Unix(1000, 0)}
	c := customer.New(r, customer.WithClock(clk.Now))
	for i := 0; i < customer.BreakerThreshold; i++ {
		_, err := c.PartyType(context.Background(), "c1")
		require.ErrorIs(t, err, customer.ErrLookup)
		assert.NotErrorIs(t, err, customer.ErrCircuitOpen)
	}
	require.Equal(t, customer.BreakerThreshold, r.calls)

	_, err := c.PartyType(context.Background(), "c1")
	require.ErrorIs(t, err, customer.ErrCircuitOpen)
	assert.ErrorIs(t, err, customer.ErrLookup, "an open circuit is a failed lookup: dead-lettered and replayable")
	assert.Equal(t, customer.BreakerThreshold, r.calls, "no request is sent while open")

	// Still open just before the cool-down ends.
	clk.now = clk.now.Add(customer.BreakerCooldown - time.Millisecond)
	_, err = c.PartyType(context.Background(), "c1")
	require.ErrorIs(t, err, customer.ErrCircuitOpen)
}

func TestBreaker_ProbesAfterCooldownAndClosesOnSuccess(t *testing.T) {
	r := &countingRequester{err: errors.New("timeout")}
	clk := &clock{now: time.Unix(1000, 0)}
	c := customer.New(r, customer.WithClock(clk.Now))
	for i := 0; i < customer.BreakerThreshold; i++ {
		_, _ = c.PartyType(context.Background(), "c1")
	}
	clk.now = clk.now.Add(customer.BreakerCooldown)

	// The probe fails: open again for another cool-down, with one request sent.
	_, err := c.PartyType(context.Background(), "c1")
	require.ErrorIs(t, err, customer.ErrLookup)
	assert.NotErrorIs(t, err, customer.ErrCircuitOpen)
	assert.Equal(t, customer.BreakerThreshold+1, r.calls)
	_, err = c.PartyType(context.Background(), "c1")
	require.ErrorIs(t, err, customer.ErrCircuitOpen)

	// The next probe succeeds: closed, and one failure no longer trips it.
	clk.now = clk.now.Add(customer.BreakerCooldown)
	r.err, r.reply = nil, `{"partyType":"Individual"}`
	got, err := c.PartyType(context.Background(), "c1")
	require.NoError(t, err)
	assert.Equal(t, "Individual", got)
	r.err = errors.New("timeout")
	_, err = c.PartyType(context.Background(), "c1")
	assert.NotErrorIs(t, err, customer.ErrCircuitOpen)
}

func TestBreaker_AnAnswerResetsTheCount(t *testing.T) {
	r := &countingRequester{err: errors.New("timeout")}
	c := customer.New(r)
	for i := 0; i < customer.BreakerThreshold-1; i++ {
		_, _ = c.PartyType(context.Background(), "c1")
	}
	// NOT_FOUND is an answer: the service is up.
	r.err, r.reply = nil, `{"error":"customer not found","code":"NOT_FOUND"}`
	_, err := c.PartyType(context.Background(), "c1")
	require.ErrorIs(t, err, domain.ErrNotFound)
	r.err = errors.New("timeout")
	for i := 0; i < customer.BreakerThreshold-1; i++ {
		_, err = c.PartyType(context.Background(), "c1")
		assert.NotErrorIs(t, err, customer.ErrCircuitOpen)
	}
}

func TestBreaker_ACancelledCallIsNotAnOutage(t *testing.T) {
	r := &countingRequester{err: context.Canceled}
	c := customer.New(r)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < customer.BreakerThreshold+2; i++ {
		_, err := c.PartyType(ctx, "c1")
		require.ErrorIs(t, err, customer.ErrLookup)
		assert.NotErrorIs(t, err, customer.ErrCircuitOpen)
	}
	assert.Equal(t, customer.BreakerThreshold+2, r.calls)
}
