package handler_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/core/domain"
)

const usageOfferingID = "00000000-0000-4000-8000-0000000000a1"

func usageEvent(prices string) []byte {
	return []byte(`{"productOffering": {"id": "` + usageOfferingID + `", "lastUpdate": "2026-12-01T10:00:00Z", "productOfferingPrice": [` + prices + `]}}`)
}

// The usage price of an offering is the priceType "usage" entry, the usage type its unitOfMeasure,
// replicated as exact decimals together with the tax category of that price.
func TestHandleCatalogEvent_ReplicatesTheUsagePrices(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), usageEvent(`
		{"priceType": "recurring", "price": {"unit": "EUR", "value": 10}},
		{"priceType": "usage", "unitOfMeasure": "data-mb", "price": {"unit": "EUR", "value": 0.0005}, "tax": [{"taxCategory": "reduced"}]},
		{"priceType": "usage", "unitOfMeasure": "sms", "price": {"unit": "EUR", "value": 0.1}}`)))
	assert.Equal(t, usageOfferingID, uc.usageOffering)
	assert.Equal(t, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC), uc.usageAt)
	assert.Equal(t, []domain.UsagePrice{
		{UsageType: "data-mb", UnitAmount: "0.000500", Currency: "EUR", TaxCategory: "reduced"},
		{UsageType: "sms", UnitAmount: "0.100000", Currency: "EUR"},
	}, uc.usagePrices)
	assert.Equal(t, usageOfferingID, uc.offering.id, "the unit price is replicated as before")
}

func TestHandleCatalogEvent_AnOfferingWithOnlyUsagePricesStoresThemAndHasNoUnitPrice(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), usageEvent(
		`{"priceType": "usage", "unitOfMeasure": "voice", "price": {"unit": "EUR", "value": 0.02}}`)))
	assert.Len(t, uc.usagePrices, 1)
	assert.Equal(t, usageOfferingID, uc.removedID, "no unit price: deactivated as before")
}

func TestHandleCatalogEvent_AnEventWithoutUsagePricesClearsThem(t *testing.T) {
	uc := &fakeUC{usagePrices: []domain.UsagePrice{{UsageType: "old"}}}
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), usageEvent(
		`{"priceType": "recurring", "price": {"unit": "EUR", "value": 10}}`)))
	assert.Empty(t, uc.usagePrices)
	assert.Equal(t, usageOfferingID, uc.usageOffering)
}

// A usage price that cannot be priced is skipped, never failing the offering's other prices.
func TestHandleCatalogEvent_SkipsUsagePricesItCannotPrice(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), usageEvent(`
		{"priceType": "recurring", "price": {"unit": "EUR", "value": 10}},
		{"priceType": "usage", "price": {"unit": "EUR", "value": 1}},
		{"priceType": "usage", "unitOfMeasure": "bad type", "price": {"unit": "EUR", "value": 1}},
		{"priceType": "usage", "unitOfMeasure": "nocur", "price": {"value": 1}},
		{"priceType": "usage", "unitOfMeasure": "neg", "price": {"unit": "EUR", "value": -1}},
		{"priceType": "usage", "unitOfMeasure": "fine", "price": {"unit": "EUR", "value": 0.0000001}},
		{"priceType": "usage", "unitOfMeasure": "novalue", "price": {"unit": "EUR"}},
		{"priceType": "usage", "unitOfMeasure": "ok", "price": {"unit": "EUR", "value": 3}},
		{"priceType": "usage", "unitOfMeasure": "ok", "price": {"unit": "USD", "value": 4}}`)))
	assert.Equal(t, []domain.UsagePrice{{UsageType: "ok", UnitAmount: "3.000000", Currency: "EUR"}}, uc.usagePrices, "the first price of a type wins")
	assert.Equal(t, usageOfferingID, uc.offering.id)
}

func TestHandleCatalogEvent_UsagePriceFailureIsRetried(t *testing.T) {
	uc := &fakeUC{usageErr: errors.New("db down")}
	err := newHandler(uc).HandleCatalogEvent(context.Background(), usageEvent(`{"priceType": "recurring", "price": {"unit": "EUR", "value": 10}}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err))
	assert.Zero(t, uc.calls, "the unit price is written after the usage prices")
}

func TestHandleCatalogEvent_DeleteRemovesTheUsagePricesToo(t *testing.T) {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")
	payload := []byte(`{"id": "` + usageOfferingID + `", "deletedAt": "2026-12-01T10:00:00Z"}`)

	uc := &fakeUC{}
	require.NoError(t, newHandler(uc).HandleCatalogEvent(ctx, payload))
	assert.Equal(t, usageOfferingID, uc.usageRemoved)
	assert.Equal(t, usageOfferingID, uc.removedID)

	failing := &fakeUC{usageErr: errors.New("db down")}
	assert.Error(t, newHandler(failing).HandleCatalogEvent(ctx, payload))
	assert.Zero(t, failing.calls)
}
