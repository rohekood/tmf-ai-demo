package domain_test

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/core/domain"
)

func TestNewMessage_BuildsTheNotificationOfEachType(t *testing.T) {
	now := time.Date(2026, 12, 25, 10, 0, 0, 0, time.FixedZone("x", 3600))
	orderID := uuid.NewString()

	created := domain.NewMessage(domain.TypeOrderCreated, "cust-1", orderID, now)
	completed := domain.NewMessage(domain.TypeOrderCompleted, "cust-1", orderID, now)

	assert.NotEqual(t, created.ID, completed.ID)
	_, err := uuid.Parse(created.ID)
	require.NoError(t, err)
	assert.Equal(t, "Order received", created.Subject)
	assert.Contains(t, created.Content, orderID)
	assert.Equal(t, "Order completed", completed.Subject)
	assert.Contains(t, completed.Content, orderID)
	for _, m := range []domain.Message{created, completed} {
		assert.Equal(t, domain.StateInitial, m.State)
		assert.Equal(t, domain.ChannelLog, m.ChannelType)
		assert.Equal(t, "cust-1", m.CustomerID)
		assert.Equal(t, orderID, m.OrderID)
		assert.Equal(t, now.UTC(), m.CreatedAt)
		assert.Nil(t, m.SendTime)
	}
}

func TestNewMessage_HeldCancelledAndRejectedHaveTheirOwnText(t *testing.T) {
	orderID := uuid.NewString()
	want := map[string]string{
		domain.TypeOrderHeld: "Order on hold", domain.TypeOrderCancelled: "Order cancelled", domain.TypeOrderRejected: "Order not approved",
	}
	for typ, subject := range want {
		m := domain.NewMessage(typ, "cust-1", orderID, time.Now())
		assert.Equal(t, subject, m.Subject, typ)
		assert.Equal(t, typ, m.Type)
		assert.Contains(t, m.Content, orderID)
		assert.Equal(t, domain.StateInitial, m.State)
	}
}

func TestOrderEventValidate(t *testing.T) {
	ok := uuid.NewString()
	assert.NoError(t, domain.OrderEvent{OrderID: ok, CustomerID: "c"}.Validate())
	assert.NoError(t, domain.OrderEvent{OrderID: ok}.Validate(), "an empty customerId is the use case's to skip")
	assert.ErrorIs(t, domain.OrderEvent{OrderID: "nope", CustomerID: "c"}.Validate(), domain.ErrInvalidEvent)
	assert.ErrorIs(t, domain.OrderEvent{OrderID: ok, CustomerID: strings.Repeat("x", 129)}.Validate(), domain.ErrInvalidEvent)
	assert.NoError(t, domain.OrderEvent{OrderID: ok, CustomerID: strings.Repeat("x", 128)}.Validate())
}

func TestValidCustomerID(t *testing.T) {
	assert.False(t, domain.ValidCustomerID(""))
	assert.True(t, domain.ValidCustomerID("c"))
	assert.True(t, domain.ValidCustomerID(strings.Repeat("x", 128)))
	assert.False(t, domain.ValidCustomerID(strings.Repeat("x", 129)))
}

func TestPointsRule(t *testing.T) {
	tests := []struct {
		name     string
		items    string
		points   int64
		basis    string
		currency string
	}{
		{"no items at all", ``, 0, "0.00", ""},
		{"null items", `null`, 0, "0.00", ""},
		{"an empty list", `[]`, 0, "0.00", ""},
		{"one item, quantity one", `[{"unitAmount": 49.99, "currency": "EUR", "quantity": 1}]`, 49, "49.99", "EUR"},
		{"a missing quantity counts once", `[{"unitAmount": 10, "currency": "EUR"}]`, 10, "10.00", "EUR"},
		{"quantity multiplies", `[{"unitAmount": 19.99, "quantity": 3, "currency": "EUR"}]`, 59, "59.97", "EUR"},
		{"items add up before rounding down", `[{"unitAmount": 0.6, "quantity": 1},{"unitAmount": 0.6, "currency": "SEK"}]`, 1, "1.20", "SEK"},
		{"a quantity of zero adds nothing", `[{"unitAmount": 10, "quantity": 0}]`, 0, "0.00", ""},
		{"below one currency unit earns nothing", `[{"unitAmount": 0.99, "currency": "EUR"}]`, 0, "0.99", "EUR"},
		{"the recurring itemPrice wins over unitAmount", `[{"unitAmount": 1, "currency": "EUR", "quantity": 2, "itemPrice": [{"priceType": "recurring", "unitPrice": 30}]}]`, 60, "60.00", "EUR"},
		{"a one-time fee earns nothing", `[{"unitAmount": 20, "currency": "EUR", "itemPrice": [{"priceType": "oneTime", "unitPrice": 99}, {"priceType": "recurring", "unitPrice": 20}]}]`, 20, "20.00", "EUR"},
		{"an item priced by a one-time fee only falls back to unitAmount", `[{"unitAmount": 5, "itemPrice": [{"priceType": "oneTime", "unitPrice": 99}]}]`, 5, "5.00", ""},
		{"a recurring entry without a price falls back to unitAmount", `[{"unitAmount": 7, "itemPrice": [{"priceType": "recurring"}]}]`, 7, "7.00", ""},
		{"an item with no price adds nothing", `[{"quantity": 4, "currency": "EUR"},{"unitAmount": 3}]`, 3, "3.00", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			points, basis, currency, err := domain.PointsRule(json.RawMessage(tt.items), false)
			require.NoError(t, err)
			assert.Equal(t, tt.points, points)
			assert.Equal(t, tt.basis, basis)
			assert.Equal(t, tt.currency, currency)
		})
	}
}

func TestPointsRule_RefusesWhatCanNeverBeProcessed(t *testing.T) {
	for name, items := range map[string]string{
		"not a list":        `{"unitAmount": 1}`,
		"not JSON":          `[`,
		"negative price":    `[{"unitAmount": -1}]`,
		"negative quantity": `[{"unitAmount": 1, "quantity": -1}]`,
		"quantity text":     `[{"unitAmount": 1, "quantity": "many"}]`,
		"price text":        `[{"unitAmount": "cheap"}]`,
		"out of range":      `[{"unitAmount": 1e30}]`,
		"over the cap":      `[{"unitAmount": 1000000000001}]`,
		"tax rate text":     `[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1, "taxRate": "x"}]}]`,
		"negative tax rate": `[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1, "taxRate": -0.1}]}]`,
		"tax rate above 1":  `[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1, "taxRate": 1.1}]}]`,
	} {
		t.Run(name, func(t *testing.T) {
			_, _, _, err := domain.PointsRule(json.RawMessage(items), true)
			assert.ErrorIs(t, err, domain.ErrInvalidEvent)
		})
	}
}

func TestPointsRule_GrossAddsTheItemsTaxRate(t *testing.T) {
	const items = `[{"quantity": 2, "currency": "EUR", "itemPrice": [{"priceType": "recurring", "unitPrice": 49.99, "taxRate": 0.2}]},
		{"unitAmount": 10, "currency": "EUR"},
		{"itemPrice": [{"priceType": "recurring", "unitPrice": 5, "taxRate": null}]}]`
	points, basis, _, err := domain.PointsRule(json.RawMessage(items), true)
	require.NoError(t, err)
	assert.Equal(t, int64(134), points, "2 x 49.99 x 1.2 = 119.976, plus the untaxed 10 and 5")
	assert.Equal(t, "134.98", basis)

	points, basis, _, err = domain.PointsRule(json.RawMessage(items), false)
	require.NoError(t, err)
	assert.Equal(t, int64(114), points, "net ignores the tax rate")
	assert.Equal(t, "114.98", basis)

	_, _, _, err = domain.PointsRule(json.RawMessage(`[{"itemPrice": [{"priceType": "recurring", "unitPrice": 1, "taxRate": 7}]}]`), false)
	assert.NoError(t, err, "net never reads the tax rate")
}

func TestRules_ExpiresAt(t *testing.T) {
	at := time.Date(2026, 1, 31, 10, 0, 0, 0, time.FixedZone("x", 3600))
	assert.Nil(t, domain.Rules{}.ExpiresAt(at), "the default: points never expire")
	assert.Nil(t, domain.Rules{ExpiryDays: -1}.ExpiresAt(at))
	got := domain.Rules{ExpiryDays: 365}.ExpiresAt(at)
	require.NotNil(t, got)
	assert.Equal(t, time.Date(2027, 1, 31, 9, 0, 0, 0, time.UTC), *got)
}
