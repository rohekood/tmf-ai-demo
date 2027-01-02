package customer_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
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

// finalRetryWait is how long pkg/rabbitmq waits before an event's last attempt.
const finalRetryWait = rabbitmq.DefaultRetryBackoff << (rabbitmq.DefaultMaxRetries - 1)

func TestBreaker_CooldownEndsBeforeTheLastRetry(t *testing.T) {
	// If this fails the breaker can dead-letter events that Customer Management could answer.
	assert.Less(t, customer.BreakerCooldown, finalRetryWait)
}

func TestBreaker_RecoversWithinTheRetryWindowOfAShortOutage(t *testing.T) {
	r := &countingRequester{err: errors.New("timeout")}
	clk := &clock{now: time.Unix(1000, 0)}
	c := customer.New(r, customer.WithClock(clk.Now))
	for i := 0; i < customer.BreakerThreshold; i++ {
		_, _ = c.PartyType(context.Background(), "c1")
	}
	// Customer Management is back. An event arrives, fails fast, and is retried by the
	// consumer on its backoff: its last attempt must reach the service and succeed.
	r.err, r.reply = nil, `{"partyType":"Individual"}`
	var got string
	var err error
	delay := rabbitmq.DefaultRetryBackoff
	for attempt := 0; attempt <= rabbitmq.DefaultMaxRetries; attempt++ {
		if got, err = c.PartyType(context.Background(), "c1"); err == nil {
			break
		}
		require.ErrorIs(t, err, customer.ErrCircuitOpen)
		clk.now = clk.now.Add(delay)
		delay *= 2
	}
	require.NoError(t, err, "the event must not dead-letter once the service is back")
	assert.Equal(t, "Individual", got)
}

func TestBreaker_StillFailsFastDuringAnOutage(t *testing.T) {
	r := &countingRequester{err: errors.New("timeout")}
	clk := &clock{now: time.Unix(1000, 0)}
	c := customer.New(r, customer.WithClock(clk.Now))
	for i := 0; i < customer.BreakerThreshold; i++ {
		_, _ = c.PartyType(context.Background(), "c1")
	}
	// Within the cool-down nothing is sent, however many events arrive.
	clk.now = clk.now.Add(customer.BreakerCooldown / 2)
	for i := 0; i < 10; i++ {
		_, err := c.PartyType(context.Background(), "c1")
		require.ErrorIs(t, err, customer.ErrCircuitOpen)
	}
	assert.Equal(t, customer.BreakerThreshold, r.calls)
}

type blockingRequester struct {
	entered chan struct{}
	release chan struct{}
	calls   atomic.Int32
}

func (b *blockingRequester) RequestToExchange(ctx context.Context, _, _ string, _ any) ([]byte, error) {
	if b.calls.Add(1) > int32(customer.BreakerThreshold) {
		b.entered <- struct{}{}
		<-b.release
		return []byte(`{"partyType":"Individual"}`), nil
	}
	return nil, errors.New("timeout")
}

func TestBreaker_HalfOpenAllowsOneProbeAtATime(t *testing.T) {
	r := &blockingRequester{entered: make(chan struct{}, 2), release: make(chan struct{})}
	clk := &clock{now: time.Unix(1000, 0)}
	c := customer.New(r, customer.WithClock(clk.Now))
	for i := 0; i < customer.BreakerThreshold; i++ {
		_, _ = c.PartyType(context.Background(), "c1")
	}
	clk.now = clk.now.Add(customer.BreakerCooldown)

	done := make(chan error, 1)
	go func() { _, err := c.PartyType(context.Background(), "c1"); done <- err }()
	<-r.entered // the probe is in flight

	_, err := c.PartyType(context.Background(), "c1")
	require.ErrorIs(t, err, customer.ErrCircuitOpen, "a second query is not a second probe")
	close(r.release)
	require.NoError(t, <-done)
	_, err = c.PartyType(context.Background(), "c1")
	assert.NotErrorIs(t, err, customer.ErrCircuitOpen, "the probe's answer closed the circuit")
}

func TestBreaker_ACancelledProbeReleasesTheProbe(t *testing.T) {
	r := &countingRequester{err: errors.New("timeout")}
	clk := &clock{now: time.Unix(1000, 0)}
	c := customer.New(r, customer.WithClock(clk.Now))
	for i := 0; i < customer.BreakerThreshold; i++ {
		_, _ = c.PartyType(context.Background(), "c1")
	}
	clk.now = clk.now.Add(customer.BreakerCooldown)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r.err = context.Canceled
	_, _ = c.PartyType(ctx, "c1")
	_, err := c.PartyType(context.Background(), "c1")
	assert.NotErrorIs(t, err, customer.ErrCircuitOpen, "the next query probes")
}

// panickingRequester fails BreakerThreshold times (opening the circuit), panics on the probe
// that follows, then answers.
type panickingRequester struct{ calls int }

func (p *panickingRequester) RequestToExchange(context.Context, string, string, any) ([]byte, error) {
	p.calls++
	switch {
	case p.calls <= customer.BreakerThreshold:
		return nil, errors.New("timeout")
	case p.calls == customer.BreakerThreshold+1:
		panic("requester blew up")
	}
	return []byte(`{"partyType":"Individual"}`), nil
}

func TestBreaker_APanickingProbeReleasesTheProbe(t *testing.T) {
	clk := &clock{now: time.Unix(1000, 0)}
	c := customer.New(&panickingRequester{}, customer.WithClock(clk.Now))
	for i := 0; i < customer.BreakerThreshold; i++ {
		_, _ = c.PartyType(context.Background(), "c1")
	}
	clk.now = clk.now.Add(customer.BreakerCooldown)

	assert.PanicsWithValue(t, "requester blew up", func() { _, _ = c.PartyType(context.Background(), "c1") })

	got, err := c.PartyType(context.Background(), "c1")
	require.NoError(t, err, "the next call probes again: the breaker is not wedged open")
	assert.Equal(t, "Individual", got)
}

func TestEmail_AsksForTheContactAndNothingElseCarriesIt(t *testing.T) {
	r := &fakeRequester{reply: `{"id":"c1","partyType":"Individual","email":"a@example.test"}`}
	got, err := customer.New(r).Email(context.Background(), "c1")
	require.NoError(t, err)
	assert.Equal(t, "a@example.test", got)
	assert.Equal(t, "query.customer.get", r.key)
	assert.Equal(t, map[string]string{"customerId": "c1", "contact": "email"}, r.payload,
		"the reply carries the address only when the request asks for it")
	assert.True(t, r.deadline)

	// The party type lookup never asks for the address.
	p := &fakeRequester{reply: `{"partyType":"Individual"}`}
	_, err = customer.New(p).PartyType(context.Background(), "c1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"customerId": "c1"}, p.payload)
}

func TestEmail_NoAddressIsNoContact(t *testing.T) {
	for name, reply := range map[string]string{
		"not recorded": `{"id":"c1","partyType":"Individual"}`,
		"unknown":      `{"error":"customer not found","code":"NOT_FOUND"}`,
	} {
		_, err := customer.New(&fakeRequester{reply: reply}).Email(context.Background(), "c1")
		assert.ErrorIs(t, err, domain.ErrNoContact, name)
	}
}

func TestEmail_AFailedLookupIsRetryable(t *testing.T) {
	_, err := customer.New(&fakeRequester{err: errors.New("timeout")}).Email(context.Background(), "c1")
	require.ErrorIs(t, err, customer.ErrLookup)
	assert.NotErrorIs(t, err, domain.ErrNoContact)
}

func TestEmail_PresentsTheContactTokenOnTheContactQueryOnly(t *testing.T) {
	r := &fakeRequester{reply: `{"id":"c1","partyType":"Individual","email":"a@example.test"}`}
	c := customer.New(r, customer.WithContactToken("s3cret-token"))
	_, err := c.Email(context.Background(), "c1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"customerId": "c1", "contact": "email", "contactToken": "s3cret-token"}, r.payload)

	_, err = c.PartyType(context.Background(), "c1")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"customerId": "c1"}, r.payload, "the token goes only where it is needed")
}

// A refusal of the contact query (no or a wrong token) is a failed lookup, never "no contact": the
// misconfiguration is retried and visible, not a silent no-address refusal.
func TestEmail_AForbiddenReplyIsAFailedLookupThatDoesNotCarryTheToken(t *testing.T) {
	r := &fakeRequester{reply: `{"error":"contact query not permitted","code":"FORBIDDEN"}`}
	_, err := customer.New(r, customer.WithContactToken("s3cret-token")).Email(context.Background(), "c1")
	require.ErrorIs(t, err, customer.ErrLookup)
	assert.NotErrorIs(t, err, domain.ErrNoContact)
	assert.NotContains(t, err.Error(), "s3cret-token")
	assert.Contains(t, err.Error(), "FORBIDDEN")
}
