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
		s, err := domain.NewOrderSLA(domain.PlacedOrder{OrderID: orderUUID}, tNow, domain.OrderSLARules{"*": time.Hour})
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
		assert.False(t, s.MarkBreached(tNow.Add(9*time.Hour)), end)
		assert.Nil(t, s.BreachedAt)
		assert.False(t, s.Close(domain.OrderSLACancelled, tNow.Add(time.Hour)), "final")
		assert.Equal(t, end, s.Status)
	}
}
