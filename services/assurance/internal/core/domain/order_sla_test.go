package domain_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/assurance/internal/core/domain"
)

const orderUUID = "0b6c3e0e-3f7a-4c0a-9a0e-6d0f6f0a1b2c"

var tNow = time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)

func TestIsB2B(t *testing.T) {
	for in, want := range map[string]bool{"Organization": true, " organization ": true, "Individual": false, "INDIVIDUAL": false} {
		got, err := domain.IsB2B(in)
		require.NoError(t, err, in)
		assert.Equal(t, want, got, in)
	}
	for _, in := range []string{"", "Company", "unknown"} {
		_, err := domain.IsB2B(in)
		assert.ErrorIs(t, err, domain.ErrUnclassifiedCustomer, in)
	}
}

func TestOrderSLARules_DueDateFromTheTable(t *testing.T) {
	rules := domain.OrderSLARules{"*": 96 * time.Hour, "cust-7": 48 * time.Hour}
	d, ok := rules.Duration("cust-7")
	assert.True(t, ok)
	assert.Equal(t, 48*time.Hour, d, "the customer's own rule wins")
	d, ok = rules.Duration("cust-8")
	assert.True(t, ok)
	assert.Equal(t, 96*time.Hour, d, "the default rule")
	_, ok = domain.OrderSLARules{"cust-7": time.Hour}.Duration("cust-8")
	assert.False(t, ok)

	d, _ = domain.DefaultOrderSLARules().Duration("anyone")
	assert.Equal(t, domain.DefaultOrderSLA, d)
	assert.Equal(t, 120*time.Hour, domain.DefaultOrderSLA)
}

func TestParseOrderSLARules(t *testing.T) {
	r, err := domain.ParseOrderSLARules("")
	require.NoError(t, err)
	assert.Equal(t, domain.DefaultOrderSLARules(), r)

	r, err = domain.ParseOrderSLARules(" *=96h , cust-7=90m ")
	require.NoError(t, err)
	assert.Equal(t, domain.OrderSLARules{"*": 96 * time.Hour, "cust-7": 90 * time.Minute}, r)
	assert.Equal(t, "*=96h0m0s,cust-7=1h30m0s", r.String())

	long := make([]byte, 129)
	for i := range long {
		long[i] = 'a'
	}
	for _, bad := range []string{"96h", "=96h", "c=abc", "c=0s", "c=-1h", string(long) + "=1h"} {
		_, err := domain.ParseOrderSLARules(bad)
		assert.Error(t, err, bad)
	}
}

func TestPlacedOrder_Validate(t *testing.T) {
	assert.NoError(t, domain.PlacedOrder{OrderID: orderUUID, SagaID: "s", CustomerID: "c"}.Validate())
	for name, o := range map[string]domain.PlacedOrder{
		"no id":       {},
		"not a uuid":  {OrderID: "order-1"},
		"long saga":   {OrderID: orderUUID, SagaID: string(make([]byte, 129))},
		"long custom": {OrderID: orderUUID, CustomerID: string(make([]byte, 129))},
	} {
		assert.ErrorIs(t, o.Validate(), domain.ErrInvalidRequest, name)
	}
}

func TestNewOrderSLA(t *testing.T) {
	s, err := domain.NewOrderSLA(domain.PlacedOrder{OrderID: orderUUID, SagaID: "s", CustomerID: "cust-7"}, tNow,
		domain.OrderSLARules{"*": time.Hour, "cust-7": 2 * time.Hour})
	require.NoError(t, err)
	assert.Equal(t, domain.OrderSLAOpen, s.Status)
	assert.Equal(t, tNow, s.PlacedAt)
	assert.Equal(t, tNow.Add(2*time.Hour), s.DueAt)
	assert.NotEmpty(t, s.ID)
	assert.Equal(t, orderUUID, s.OrderID)

	_, err = domain.NewOrderSLA(domain.PlacedOrder{OrderID: orderUUID, CustomerID: "x"}, tNow, domain.OrderSLARules{})
	assert.Error(t, err)
}

func TestOrderSLA_BreachesOnceAndOnlyWhileOpen(t *testing.T) {
	fresh := func() domain.OrderSLA {
		s, err := domain.NewOrderSLA(domain.PlacedOrder{OrderID: orderUUID, CustomerID: "org-1"}, tNow, domain.OrderSLARules{"*": time.Hour})
		require.NoError(t, err)
		return s
	}
	s := fresh()
	assert.False(t, s.MarkBreached(tNow.Add(time.Hour)), "due exactly now is not yet late")
	assert.True(t, s.MarkBreached(tNow.Add(time.Hour+time.Second)))
	require.NotNil(t, s.BreachedAt)
	assert.False(t, s.MarkBreached(tNow.Add(5*time.Hour)), "once")

	for _, end := range []string{domain.OrderSLAFulfilled, domain.OrderSLACancelled} {
		s := fresh()
		assert.True(t, s.Close(end, tNow.Add(time.Minute)))
		assert.NotEmpty(t, s.CustomerID, "an open B2B clock keeps its customer id")
		assert.False(t, s.MarkBreached(tNow.Add(9*time.Hour)), end)
		assert.Nil(t, s.BreachedAt)
		assert.False(t, s.Close(domain.OrderSLACancelled, tNow.Add(time.Hour)), "final")
		assert.Equal(t, end, s.Status)
	}
}

func TestOrderLookupDelayDoublesUpToTheCap(t *testing.T) {
	assert.Equal(t, domain.OrderLookupRetryBase, domain.OrderLookupDelay(0))
	assert.Equal(t, domain.OrderLookupRetryBase, domain.OrderLookupDelay(-3))
	assert.Equal(t, 2*domain.OrderLookupRetryBase, domain.OrderLookupDelay(1))
	assert.Equal(t, 4*domain.OrderLookupRetryBase, domain.OrderLookupDelay(2))
	assert.Equal(t, domain.OrderLookupRetryMax, domain.OrderLookupDelay(6), "15s<<6 is over the cap")
	assert.Equal(t, domain.OrderLookupRetryMax, domain.OrderLookupDelay(40), "a long outage does not overflow")
}

// The delay doubles per attempt and never passes the cap, for every attempt count: the shift of
// the base overflows int64 from attempt 30, and from attempt 55 it wraps to zero, so each count is
// checked against a delay computed without a shift.
func TestOrderLookupDelayIsTheCappedDoublingForEveryAttemptCount(t *testing.T) {
	want := domain.OrderLookupRetryBase
	for attempts := 0; attempts <= 70; attempts++ {
		assert.Equal(t, want, domain.OrderLookupDelay(attempts), "attempts %d", attempts)
		assert.Positive(t, domain.OrderLookupDelay(attempts), "attempts %d", attempts)
		assert.LessOrEqual(t, domain.OrderLookupDelay(attempts), domain.OrderLookupRetryMax, "attempts %d", attempts)
		if want = 2 * want; want > domain.OrderLookupRetryMax {
			want = domain.OrderLookupRetryMax
		}
	}
}

func TestPendingOrderLifecycle(t *testing.T) {
	o := domain.PlacedOrder{OrderID: orderUUID, SagaID: "s", CustomerID: "org-1"}
	p := domain.NewPendingOrderSLA(o, tNow)
	assert.Equal(t, domain.OrderSLAPending, p.Status)
	assert.Equal(t, tNow, p.PlacedAt)
	assert.Equal(t, tNow.Add(domain.OrderLookupDelay(0)), *p.NextAttemptAt)

	p.Defer(tNow.Add(time.Minute))
	assert.Equal(t, 1, p.Attempts)
	assert.Equal(t, tNow.Add(time.Minute+domain.OrderLookupDelay(1)), *p.NextAttemptAt)
	assert.False(t, p.MarkBreached(tNow.Add(99*time.Hour)), "a pending order never breaches")

	opened := p
	ok, err := opened.Activate(domain.OrderSLARules{"*": 2 * time.Hour}, tNow.Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, domain.OrderSLAOpen, opened.Status)
	assert.Equal(t, tNow.Add(2*time.Hour), opened.DueAt, "from the placement")
	assert.Nil(t, opened.NextAttemptAt)
	ok, err = opened.Activate(domain.OrderSLARules{"*": time.Hour}, tNow)
	require.NoError(t, err)
	assert.False(t, ok, "only a pending order opens")
	assert.Equal(t, tNow.Add(2*time.Hour), opened.DueAt)

	noRule := p
	ok, err = noRule.Activate(domain.OrderSLARules{"x": time.Hour}, tNow)
	assert.Error(t, err)
	assert.False(t, ok)
	assert.Equal(t, domain.OrderSLAPending, noRule.Status)

	resolved := p
	assert.True(t, resolved.Resolve(domain.OrderSLANotB2B, tNow))
	assert.Equal(t, domain.OrderSLANotB2B, resolved.Status)
	assert.Nil(t, resolved.NextAttemptAt)
	assert.Empty(t, resolved.CustomerID, "a row that never becomes a clock keeps no customer id")
	assert.NotEmpty(t, p.CustomerID)
	unclassified := p
	assert.True(t, unclassified.Resolve(domain.OrderSLAUnclassified, tNow))
	assert.Empty(t, unclassified.CustomerID)
	assert.False(t, resolved.Resolve(domain.OrderSLAUnclassified, tNow), "final")
	assert.False(t, resolved.Close(domain.OrderSLACancelled, tNow), "final")

	closed := p
	assert.True(t, closed.Close(domain.OrderSLACancelled, tNow), "an end event closes a pending order")
	assert.Nil(t, closed.NextAttemptAt)
	assert.Empty(t, closed.CustomerID, "a pending row closed by an end event keeps no customer id")
	open := opened
	assert.False(t, open.Resolve(domain.OrderSLANotB2B, tNow), "an open clock is not resolved")
}

func TestNewOrderTombstone(t *testing.T) {
	s := domain.NewOrderTombstone(orderUUID, domain.OrderSLAFulfilled, tNow)
	assert.Equal(t, orderUUID, s.OrderID)
	assert.Equal(t, domain.OrderSLAFulfilled, s.Status)
	assert.Empty(t, s.CustomerID)
	assert.Equal(t, &tNow, s.ClosedAt)
	assert.True(t, s.Tombstone)
	assert.False(t, s.MarkBreached(tNow.Add(99*time.Hour)))
	assert.False(t, s.Close(domain.OrderSLACancelled, tNow), "final")
}

func TestOrderSLA_ACloseInThePlacementInstantIsNotATombstone(t *testing.T) {
	s := domain.NewPendingOrderSLA(domain.PlacedOrder{OrderID: orderUUID, CustomerID: "org-1"}, tNow)
	require.True(t, s.Close(domain.OrderSLACancelled, tNow), "a frozen clock closes in the placement instant")
	assert.Empty(t, s.CustomerID)
	assert.Equal(t, *s.ClosedAt, s.PlacedAt, "indistinguishable from a tombstone by its timestamps")
	assert.False(t, s.Tombstone, "only NewOrderTombstone sets the marker")
}
