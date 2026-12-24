package handler_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/adapter/handler"
	"tmf/services/pricing/internal/core/domain"
)

type fakeUC struct {
	session  domain.CartSession
	offering struct {
		id       string
		amount   float64
		currency string
	}
	customerID, tier string
	err              error
	calls            int
}

func (f *fakeUC) PriceCart(_ context.Context, s domain.CartSession) error {
	f.calls++
	f.session = s
	return f.err
}

func (f *fakeUC) SyncOffering(_ context.Context, id string, amount float64, currency string) error {
	f.calls++
	f.offering.id, f.offering.amount, f.offering.currency = id, amount, currency
	return f.err
}

func (f *fakeUC) SyncCustomerTier(_ context.Context, id, tier string) error {
	f.calls++
	f.customerID, f.tier = id, tier
	return f.err
}

func newHandler(uc *fakeUC) *handler.PricingHandler { return handler.NewPricingHandler(uc, uc, uc) }

func TestHandleCartUpdated(t *testing.T) {
	uc := &fakeUC{}
	err := newHandler(uc).HandleCartUpdated(context.Background(), []byte(`{
		"id": "c1", "customerId": "u1", "version": 3, "status": "Active",
		"items": [{"id": "i1", "offeringId": "o1", "quantity": 2, "unitAmount": 9}]}`))
	require.NoError(t, err)
	assert.Equal(t, domain.CartSession{CartID: "c1", CustomerID: "u1", Version: 3,
		Items: []domain.CartItem{{ID: "i1", OfferingID: "o1", Quantity: 2}}}, uc.session)
}

func TestHandleCartUpdated_UseCaseErrorIsReturned(t *testing.T) {
	uc := &fakeUC{err: errors.New("db down")}
	err := newHandler(uc).HandleCartUpdated(context.Background(), []byte(`{"id": "c1"}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err))
}

func TestHandlers_RejectPayloadsThatCanNeverBeProcessed(t *testing.T) {
	cases := map[string]struct {
		call    func(h *handler.PricingHandler, payload []byte) error
		payload string
	}{
		"cart malformed":        {func(h *handler.PricingHandler, p []byte) error { return h.HandleCartUpdated(context.Background(), p) }, `{`},
		"cart without id":       {func(h *handler.PricingHandler, p []byte) error { return h.HandleCartUpdated(context.Background(), p) }, `{}`},
		"catalog malformed":     {func(h *handler.PricingHandler, p []byte) error { return h.HandleCatalogEvent(context.Background(), p) }, `{`},
		"catalog without id":    {func(h *handler.PricingHandler, p []byte) error { return h.HandleCatalogEvent(context.Background(), p) }, `{"productOffering": {}}`},
		"catalog without offer": {func(h *handler.PricingHandler, p []byte) error { return h.HandleCatalogEvent(context.Background(), p) }, `{}`},
		"catalog without price": {func(h *handler.PricingHandler, p []byte) error { return h.HandleCatalogEvent(context.Background(), p) }, `{"productOffering": {"id": "o1", "productOfferingPrice": [{"priceType": "usage"}]}}`},
		"customer malformed":    {func(h *handler.PricingHandler, p []byte) error { return h.HandleCustomerEvent(context.Background(), p) }, `{`},
		"customer without id":   {func(h *handler.PricingHandler, p []byte) error { return h.HandleCustomerEvent(context.Background(), p) }, `{}`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			uc := &fakeUC{}
			err := tc.call(newHandler(uc), []byte(tc.payload))
			require.Error(t, err)
			assert.True(t, rabbitmq.IsPermanent(err), "must be dead-lettered, not retried")
			assert.Zero(t, uc.calls)
		})
	}
}

const offeringEvent = `{"productOffering": {"id": "o1", "productOfferingPrice": [
	{"priceType": "usage", "price": {"unit": "EUR", "value": 1}},
	{"priceType": "one_time", "price": {"unit": "EUR", "value": 99}},
	{"priceType": "recurring", "price": {"unit": "USD", "value": 49.9}}]}}`

func TestHandleCatalogEvent_PrefersTheRecurringPrice(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(offeringEvent)))
	assert.Equal(t, "o1", uc.offering.id)
	assert.InDelta(t, 49.9, uc.offering.amount, 1e-9)
	assert.Equal(t, "USD", uc.offering.currency)
}

func TestHandleCatalogEvent_FallsBackToTheOneTimePrice(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"productOffering": {"id": "o2", "productOfferingPrice": [{"priceType": "one_time", "price": {"unit": "EUR", "value": 99}}]}}`
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
	assert.InDelta(t, 99, uc.offering.amount, 1e-9)
}

func TestHandleCatalogEvent_IgnoresDeletes(t *testing.T) {
	uc := &fakeUC{}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")
	require.NoError(t, newHandler(uc).HandleCatalogEvent(ctx, []byte(`{"id": "o1"}`)))
	assert.Zero(t, uc.calls)
}

func TestHandleCatalogEvent_UseCaseErrorIsReturned(t *testing.T) {
	uc := &fakeUC{err: errors.New("db down")}
	require.Error(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(offeringEvent)))
}

func TestHandleCustomerEvent_ReadsTheTierCharacteristic(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"id": "u1", "name": "Ann", "characteristics": [{"name": "segment", "value": "x"}, {"name": "tier", "value": "VIP"}]}`
	require.NoError(t, newHandler(uc).HandleCustomerEvent(context.Background(), []byte(payload)))
	assert.Equal(t, "u1", uc.customerID)
	assert.Equal(t, "VIP", uc.tier)
}

func TestHandleCustomerEvent_DefaultsToStandard(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, newHandler(uc).HandleCustomerEvent(context.Background(), []byte(`{"id": "u2"}`)))
	assert.Equal(t, domain.TierStandard, uc.tier)
}

func TestHandleCustomerEvent_UseCaseErrorIsReturned(t *testing.T) {
	uc := &fakeUC{err: errors.New("db down")}
	require.Error(t, newHandler(uc).HandleCustomerEvent(context.Background(), []byte(`{"id": "u2"}`)))
}
