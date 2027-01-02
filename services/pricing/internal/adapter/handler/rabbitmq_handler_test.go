package handler_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/adapter/handler"
	"tmf/services/pricing/internal/core/domain"
)

type fakeUC struct {
	session  domain.CartSession
	offering struct {
		id          string
		amount      float64
		currency    string
		taxCategory string
		at          time.Time
	}
	price            domain.ListPrice
	removedID        string
	removedAt        time.Time
	customerAt       time.Time
	country          string
	customerID, tier string
	campaign         domain.Campaign
	err              error
	calls            int
	// usage* record the usage price calls (they do not count in calls).
	usageOffering string
	usagePrices   []domain.UsagePrice
	usageAt       time.Time
	usageRemoved  string
	usageErr      error
}

func (f *fakeUC) PriceCart(_ context.Context, s domain.CartSession) error {
	f.calls++
	f.session = s
	return f.err
}

func (f *fakeUC) SyncOffering(_ context.Context, price domain.ListPrice) error {
	f.calls++
	f.price = price
	f.offering.id, f.offering.amount, f.offering.currency, f.offering.taxCategory, f.offering.at = price.OfferingID, price.Amount, price.Currency, price.TaxCategory, price.UpdatedAt
	return f.err
}

func (f *fakeUC) RemoveOffering(_ context.Context, id string, at time.Time) error {
	f.calls++
	f.removedID, f.removedAt = id, at
	return f.err
}

func (f *fakeUC) SyncUsagePrices(_ context.Context, id string, prices []domain.UsagePrice, at time.Time) error {
	f.usageOffering, f.usagePrices, f.usageAt = id, prices, at
	return f.usageErr
}

func (f *fakeUC) RemoveUsagePrices(_ context.Context, id string, at time.Time) error {
	f.usageRemoved, f.usageAt = id, at
	return f.usageErr
}

func (f *fakeUC) SyncCustomerTier(_ context.Context, id, tier, country string, at time.Time) error {
	f.calls++
	f.customerID, f.tier, f.country, f.customerAt = id, tier, country, at
	return f.err
}

func (f *fakeUC) SyncCampaign(_ context.Context, c domain.Campaign) error {
	f.calls++
	f.campaign = c
	return f.err
}

func (f *fakeUC) RemoveCampaign(_ context.Context, id string, at time.Time) error {
	f.calls++
	f.removedID, f.removedAt = id, at
	return f.err
}

func newHandler(uc *fakeUC) *handler.PricingHandler { return handler.NewPricingHandler(uc, uc, uc, uc) }

func TestHandleCartUpdated(t *testing.T) {
	uc := &fakeUC{}
	err := newHandler(uc).HandleCartUpdated(context.Background(), []byte(`{
		"id": "00000000-0000-4000-8000-0000000000d1", "customerId": "00000000-0000-4000-8000-0000000000b1", "version": 3, "status": "Active",
		"items": [{"id": "i1", "offeringId": "o1", "quantity": 2, "unitAmount": 9}]}`))
	require.NoError(t, err)
	assert.Equal(t, domain.CartSession{CartID: "00000000-0000-4000-8000-0000000000d1", CustomerID: "00000000-0000-4000-8000-0000000000b1", Version: 3,
		Items: []domain.CartItem{{ID: "i1", OfferingID: "o1", Quantity: 2}}}, uc.session)
}

func TestHandleCartUpdated_WithoutCustomerReachesTheUseCase(t *testing.T) {
	uc := &fakeUC{}
	err := newHandler(uc).HandleCartUpdated(context.Background(), []byte(`{"id": "00000000-0000-4000-8000-0000000000d1", "version": 1}`))
	require.NoError(t, err)
	assert.Equal(t, 1, uc.calls)
	assert.Equal(t, domain.CartSession{CartID: "00000000-0000-4000-8000-0000000000d1", Version: 1}, uc.session)
}

func TestHandleCartUpdated_UseCaseErrorIsReturned(t *testing.T) {
	uc := &fakeUC{err: errors.New("db down")}
	err := newHandler(uc).HandleCartUpdated(context.Background(), []byte(`{"id": "00000000-0000-4000-8000-0000000000d1", "customerId": "00000000-0000-4000-8000-0000000000b1"}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err))
}

func TestHandlers_RejectPayloadsThatCanNeverBeProcessed(t *testing.T) {
	cases := map[string]struct {
		call    func(h *handler.PricingHandler, payload []byte) error
		payload string
	}{
		"cart malformed":         {func(h *handler.PricingHandler, p []byte) error { return h.HandleCartUpdated(context.Background(), p) }, `{`},
		"cart non-uuid id":       {func(h *handler.PricingHandler, p []byte) error { return h.HandleCartUpdated(context.Background(), p) }, `{"id": "c1", "customerId": "00000000-0000-4000-8000-0000000000b1"}`},
		"cart non-uuid customer": {func(h *handler.PricingHandler, p []byte) error { return h.HandleCartUpdated(context.Background(), p) }, `{"id": "00000000-0000-4000-8000-0000000000d1", "customerId": "u1"}`},
		"cart without id":        {func(h *handler.PricingHandler, p []byte) error { return h.HandleCartUpdated(context.Background(), p) }, `{}`},
		"catalog malformed":      {func(h *handler.PricingHandler, p []byte) error { return h.HandleCatalogEvent(context.Background(), p) }, `{`},
		"catalog without id":     {func(h *handler.PricingHandler, p []byte) error { return h.HandleCatalogEvent(context.Background(), p) }, `{"productOffering": {}}`},
		"catalog without offer":  {func(h *handler.PricingHandler, p []byte) error { return h.HandleCatalogEvent(context.Background(), p) }, `{}`},
		"customer malformed":     {func(h *handler.PricingHandler, p []byte) error { return h.HandleCustomerEvent(context.Background(), p) }, `{`},
		"campaign malformed":     {func(h *handler.PricingHandler, p []byte) error { return h.HandleCampaignEvent(context.Background(), p) }, `{`},
		"campaign invalid":       {func(h *handler.PricingHandler, p []byte) error { return h.HandleCampaignEvent(context.Background(), p) }, `{"id":"00000000-0000-4000-8000-0000000000c1","name":"x","discountPercent":0}`},
		"catalog non-uuid id":    {func(h *handler.PricingHandler, p []byte) error { return h.HandleCatalogEvent(context.Background(), p) }, `{"productOffering": {"id": "o1"}}`},
		"customer non-uuid id":   {func(h *handler.PricingHandler, p []byte) error { return h.HandleCustomerEvent(context.Background(), p) }, `{"id": "u1"}`},
		"campaign non-uuid id":   {func(h *handler.PricingHandler, p []byte) error { return h.HandleCampaignEvent(context.Background(), p) }, `{"id":"k1","name":"x","discountPercent":5}`},
		"customer without id":    {func(h *handler.PricingHandler, p []byte) error { return h.HandleCustomerEvent(context.Background(), p) }, `{}`},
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

const offeringEvent = `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a1", "productOfferingPrice": [
	{"priceType": "usage", "price": {"unit": "EUR", "value": 1}},
	{"priceType": "one_time", "price": {"unit": "EUR", "value": 99}},
	{"priceType": "recurring", "price": {"unit": "USD", "value": 49.9}}]}}`

func TestHandleCatalogEvent_PrefersTheRecurringPrice(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(offeringEvent)))
	assert.Equal(t, "00000000-0000-4000-8000-0000000000a1", uc.offering.id)
	assert.InDelta(t, 49.9, uc.offering.amount, 1e-9)
	assert.Equal(t, "USD", uc.offering.currency)
}

func TestHandleCatalogEvent_ReadsTheTaxCategoryOfTheChosenPrice(t *testing.T) {
	for name, tc := range map[string]struct{ tax, want string }{
		"no tax":            {``, ""},
		"empty tax":         {`, "tax": []`, ""},
		"first category":    {`, "tax": [{"taxCategory": "reduced", "taxRate": 0.1}, {"taxCategory": "other"}]`, "reduced"},
		"skips blank items": {`, "tax": [{"taxRate": 0.1}, {"taxCategory": " "}, {"taxCategory": " books "}]`, "books"},
	} {
		t.Run(name, func(t *testing.T) {
			uc := &fakeUC{}
			payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a1", "productOfferingPrice": [
				{"priceType": "usage", "price": {"unit": "EUR", "value": 1}, "tax": [{"taxCategory": "usage-only"}]},
				{"priceType": "recurring", "price": {"unit": "EUR", "value": 20}` + tc.tax + `}]}}`
			require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
			assert.Equal(t, tc.want, uc.offering.taxCategory)
		})
	}
}

// Pinned rule for an offering with several unit-price candidates: the first recurring price in
// the event wins, whatever its currency, and a later recurring price (even in another currency)
// and the one_time price (e.g. an install fee) never contribute to the unit price. A currency
// mismatch is not summed or converted; the winning price keeps its own currency.
func TestHandleCatalogEvent_FirstRecurringPriceWinsAcrossCurrencies(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a3", "productOfferingPrice": [
		{"priceType": "one_time", "price": {"unit": "EUR", "value": 99}},
		{"priceType": "recurring", "price": {"unit": "EUR", "value": 30}},
		{"priceType": "recurring", "price": {"unit": "USD", "value": 35}}]}}`
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
	assert.Equal(t, "00000000-0000-4000-8000-0000000000a3", uc.offering.id)
	assert.InDelta(t, 30, uc.offering.amount, 1e-9)
	assert.Equal(t, "EUR", uc.offering.currency)
}

func TestHandleCatalogEvent_FallsBackToTheOneTimePrice(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a2", "productOfferingPrice": [{"priceType": "one_time", "price": {"unit": "EUR", "value": 99}}]}}`
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
	assert.InDelta(t, 99, uc.offering.amount, 1e-9)
}

func TestHandleCatalogEvent_OrdersByTheOfferingsLastUpdate(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a1", "lastUpdate": "2026-12-01T10:00:00+01:00", "productOfferingPrice": [{"priceType": "one_time", "price": {"unit": "EUR", "value": 5}}]}}`
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
	assert.True(t, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Equal(uc.offering.at), "got %s", uc.offering.at)
}

func TestHandleCatalogEvent_WithoutLastUpdateIsOrderedByReceipt(t *testing.T) {
	uc := &fakeUC{}
	before := time.Now()
	payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a1", "productOfferingPrice": [{"priceType": "one_time", "price": {"unit": "EUR", "value": 5}}]}}`
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
	assert.False(t, uc.offering.at.Before(before))
}

// An offering updated to have no recurring or one_time price stops pricing carts.
func TestHandleCatalogEvent_UpdateWithoutUnitPriceRemovesTheOffering(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a1", "lastUpdate": "2026-12-01T10:00:00Z", "productOfferingPrice": [{"priceType": "usage"}]}}`
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
	assert.Equal(t, "00000000-0000-4000-8000-0000000000a1", uc.removedID)
	assert.True(t, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).Equal(uc.removedAt))
	assert.Empty(t, uc.offering.id)
}

// A deleted offering stops pricing carts, ordered by the catalog's own deletedAt.
func TestHandleCatalogEvent_DeleteIsOrderedByDeletedAt(t *testing.T) {
	uc := &fakeUC{}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")
	require.NoError(t, newHandler(uc).HandleCatalogEvent(ctx, []byte(`{"id": "00000000-0000-4000-8000-0000000000a1", "deletedAt": "2026-12-01T10:00:00+01:00"}`)))
	assert.Equal(t, "00000000-0000-4000-8000-0000000000a1", uc.removedID)
	assert.True(t, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Equal(uc.removedAt), "got %s", uc.removedAt)
}

// An event from before deletedAt existed has no safe order: it is dead-lettered, and the replica
// is not touched.
func TestHandleCatalogEvent_DeleteWithoutDeletedAtIsDeadLettered(t *testing.T) {
	uc := &fakeUC{}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")
	err := newHandler(uc).HandleCatalogEvent(ctx, []byte(`{"id": "00000000-0000-4000-8000-0000000000a1"}`))
	require.Error(t, err)
	assert.True(t, rabbitmq.IsPermanent(err))
	assert.Zero(t, uc.calls)
}

// replica mimics the repository's rule: a write applies only when strictly newer than the row.
type replica struct {
	at     time.Time
	active bool
	known  bool
}

func (r *replica) apply(at time.Time, active bool) {
	if r.known && !at.After(r.at) {
		return
	}
	r.known, r.at, r.active = true, at, active
}

type replicaUC struct {
	fakeUC
	r *replica
}

func (u *replicaUC) SyncOffering(_ context.Context, price domain.ListPrice) error {
	u.r.apply(price.UpdatedAt, true)
	return nil
}

func (u *replicaUC) RemoveOffering(_ context.Context, _ string, at time.Time) error {
	u.r.apply(at, false)
	return nil
}

func replicaHandler(r *replica) *handler.PricingHandler {
	uc := &replicaUC{r: r}
	return handler.NewPricingHandler(uc, uc, uc, uc)
}

func deleteEvent(t *testing.T, h *handler.PricingHandler, deletedAt string) {
	t.Helper()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")
	require.NoError(t, h.HandleCatalogEvent(ctx, []byte(`{"id":"00000000-0000-4000-8000-0000000000a1","deletedAt":"`+deletedAt+`"}`)))
}

func updateEvent(t *testing.T, h *handler.PricingHandler, lastUpdate string) {
	t.Helper()
	p := `{"productOffering":{"id":"00000000-0000-4000-8000-0000000000a1","lastUpdate":"` + lastUpdate + `","productOfferingPrice":[{"priceType":"one_time","price":{"unit":"EUR","value":5}}]}}`
	require.NoError(t, h.HandleCatalogEvent(context.Background(), []byte(p)))
}

// A delete followed by a newer update (the offering was re-created or re-priced): the update wins,
// even though the delete is received after it.
func TestCatalogReplica_DeleteThenNewerUpdateTheUpdateWins(t *testing.T) {
	r := &replica{}
	h := replicaHandler(r)
	updateEvent(t, h, "2026-12-01T10:00:00Z")
	updateEvent(t, h, "2026-12-01T12:00:00Z") // the re-create, processed first
	deleteEvent(t, h, "2026-12-01T11:00:00Z") // delayed delete from before it
	assert.True(t, r.active, "a delete older than the re-create must not deactivate it")
}

// A redelivered or replayed old delete after the offering was re-created does not win.
func TestCatalogReplica_RedeliveredDeleteAfterRecreateDoesNotWin(t *testing.T) {
	r := &replica{}
	h := replicaHandler(r)
	updateEvent(t, h, "2026-12-01T10:00:00Z")
	deleteEvent(t, h, "2026-12-01T11:00:00Z")
	assert.False(t, r.active)
	updateEvent(t, h, "2026-12-01T12:00:00Z") // re-created
	assert.True(t, r.active)
	deleteEvent(t, h, "2026-12-01T11:00:00Z") // the same delete, redelivered (receipt time is now)
	assert.True(t, r.active, "a replayed delete must not kill the re-created offering")
}

// A delete newer than the stored row deactivates it, whatever Pricing's own clock says.
func TestCatalogReplica_NewerDeleteDeactivates(t *testing.T) {
	r := &replica{}
	h := replicaHandler(r)
	updateEvent(t, h, "2999-01-01T10:00:00Z") // catalog clock far ahead of Pricing's
	deleteEvent(t, h, "2999-01-01T11:00:00Z")
	assert.False(t, r.active, "a delete newer than the row must deactivate it")
}

func TestHandleCatalogEvent_DeleteWithoutIDIsRejected(t *testing.T) {
	uc := &fakeUC{}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")
	err := newHandler(uc).HandleCatalogEvent(ctx, []byte(`{}`))
	require.Error(t, err)
	assert.True(t, rabbitmq.IsPermanent(err))
	assert.Zero(t, uc.calls)
}

func TestHandleCatalogEvent_DeleteWithNonUUIDIDIsDeadLettered(t *testing.T) {
	uc := &fakeUC{}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")
	err := newHandler(uc).HandleCatalogEvent(ctx, []byte(`{"id": "o1", "deletedAt": "2026-12-01T10:00:00Z"}`))
	require.ErrorIs(t, err, domain.ErrInvalidID)
	assert.True(t, rabbitmq.IsPermanent(err))
	assert.Zero(t, uc.calls)
}

func TestHandleCatalogEvent_UseCaseErrorIsReturned(t *testing.T) {
	uc := &fakeUC{err: errors.New("db down")}
	require.Error(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(offeringEvent)))
}

func TestHandleCustomerEvent_ReadsTheTierCharacteristic(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"id": "00000000-0000-4000-8000-0000000000b1", "name": "Ann", "characteristics": [{"name": "segment", "value": "x"}, {"name": "tier", "value": "VIP"}]}`
	require.NoError(t, newHandler(uc).HandleCustomerEvent(context.Background(), []byte(payload)))
	assert.Equal(t, "00000000-0000-4000-8000-0000000000b1", uc.customerID)
	assert.Equal(t, "VIP", uc.tier)
}

func TestHandleCustomerEvent_ReadsTheCountryOfThePostalAddress(t *testing.T) {
	const id = `"id": "00000000-0000-4000-8000-0000000000b1"`
	for name, mediums := range map[string]string{
		"none":                       `[]`,
		"preferred postal wins":      `[{"mediumType": "postal", "country": "LV"}, {"mediumType": "Postal", "preferred": true, "country": " ee "}]`,
		"first postal otherwise":     `[{"mediumType": "email", "preferred": true, "country": "XX"}, {"mediumType": "postal", "country": "LV"}, {"mediumType": "postal", "country": "FI"}]`,
		"a postal without a country": `[{"mediumType": "postal", "preferred": true}, {"mediumType": "postal", "country": "LV"}]`,
		"non-postal are ignored":     `[{"mediumType": "email", "country": "EE"}, {"mediumType": "phone", "country": "EE"}]`,
	} {
		uc := &fakeUC{}
		require.NoError(t, newHandler(uc).HandleCustomerEvent(context.Background(), []byte(`{`+id+`, "contactMediums": `+mediums+`}`)), name)
		want := map[string]string{"none": "", "preferred postal wins": "ee", "first postal otherwise": "LV", "a postal without a country": "LV", "non-postal are ignored": ""}[name]
		assert.Equal(t, want, uc.country, name)
	}
}

func TestHandleCustomerEvent_OrdersByUpdatedAt(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"id": "00000000-0000-4000-8000-0000000000b1", "updatedAt": "2026-12-01T10:00:00Z"}`
	require.NoError(t, newHandler(uc).HandleCustomerEvent(context.Background(), []byte(payload)))
	assert.True(t, time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC).Equal(uc.customerAt))

	before := time.Now()
	require.NoError(t, newHandler(uc).HandleCustomerEvent(context.Background(), []byte(`{"id": "00000000-0000-4000-8000-0000000000b1"}`)))
	assert.False(t, uc.customerAt.Before(before), "without updatedAt the receipt orders it")
}

func TestHandleCustomerEvent_DefaultsToStandard(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, newHandler(uc).HandleCustomerEvent(context.Background(), []byte(`{"id": "00000000-0000-4000-8000-0000000000b2"}`)))
	assert.Equal(t, domain.TierStandard, uc.tier)
}

func TestHandleCustomerEvent_UseCaseErrorIsReturned(t *testing.T) {
	uc := &fakeUC{err: errors.New("db down")}
	require.Error(t, newHandler(uc).HandleCustomerEvent(context.Background(), []byte(`{"id": "00000000-0000-4000-8000-0000000000b2"}`)))
}

const campaignEventJSON = `{"id": "00000000-0000-4000-8000-0000000000c1", "name": "Winter sale", "discountPercent": 15, "offeringIds": ["o1", "o2"],
	"validFrom": "2026-12-01T00:00:00+01:00", "validTo": "2027-01-01T00:00:00Z", "updatedAt": "2026-11-30T10:00:00Z"}`

func TestHandleCampaignEvent_ReplicatesTheCampaign(t *testing.T) {
	uc := &fakeUC{}
	require.NoError(t, newHandler(uc).HandleCampaignEvent(context.Background(), []byte(campaignEventJSON)))
	c := uc.campaign
	assert.Equal(t, "00000000-0000-4000-8000-0000000000c1", c.ID)
	assert.Equal(t, "Winter sale", c.Name)
	assert.InDelta(t, 15, c.Percent, 1e-9)
	assert.Equal(t, []string{"o1", "o2"}, c.OfferingIDs)
	assert.True(t, time.Date(2026, 11, 30, 23, 0, 0, 0, time.UTC).Equal(c.ValidFrom), "got %s", c.ValidFrom)
	assert.True(t, time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC).Equal(c.ValidTo))
	assert.True(t, time.Date(2026, 11, 30, 10, 0, 0, 0, time.UTC).Equal(c.UpdatedAt))
}

func TestHandleCampaignEvent_OpenWindowAndReceiptOrder(t *testing.T) {
	uc := &fakeUC{}
	before := time.Now()
	require.NoError(t, newHandler(uc).HandleCampaignEvent(context.Background(), []byte(`{"id":"00000000-0000-4000-8000-0000000000c1","name":"Sale","discountPercent":5}`)))
	assert.True(t, uc.campaign.ValidFrom.IsZero())
	assert.True(t, uc.campaign.ValidTo.IsZero())
	assert.Empty(t, uc.campaign.OfferingIDs)
	assert.False(t, uc.campaign.UpdatedAt.Before(before), "without updatedAt the receipt orders it")
}

func TestHandleCampaignEvent_DeleteIsOrderedByDeletedAt(t *testing.T) {
	uc := &fakeUC{}
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.campaign.deleted")
	require.NoError(t, newHandler(uc).HandleCampaignEvent(ctx, []byte(`{"id": "00000000-0000-4000-8000-0000000000c1", "deletedAt": "2026-12-01T10:00:00+01:00"}`)))
	assert.Equal(t, "00000000-0000-4000-8000-0000000000c1", uc.removedID)
	assert.True(t, time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC).Equal(uc.removedAt))

	for _, payload := range []string{`{"deletedAt": "2026-12-01T10:00:00Z"}`, `{"id": "00000000-0000-4000-8000-0000000000c1"}`, `{"id": "k1", "deletedAt": "2026-12-01T10:00:00Z"}`} {
		uc := &fakeUC{}
		err := newHandler(uc).HandleCampaignEvent(ctx, []byte(payload))
		require.Error(t, err)
		assert.True(t, rabbitmq.IsPermanent(err), payload)
		assert.Zero(t, uc.calls)
	}
}

func TestHandleCampaignEvent_UseCaseErrorIsReturned(t *testing.T) {
	uc := &fakeUC{err: errors.New("db down")}
	err := newHandler(uc).HandleCampaignEvent(context.Background(), []byte(campaignEventJSON))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err))
}

// The one_time price next to a recurring winner is replicated as the offering's fee, with its own
// currency and tax category; the recurring price stays the unit price.
func TestHandleCatalogEvent_KeepsTheFirstOneTimePriceAsTheFee(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a1", "productOfferingPrice": [
		{"priceType": "one_time", "price": {"unit": "EUR", "value": 99}, "tax": [{"taxCategory": " install "}]},
		{"priceType": "one_time", "price": {"unit": "EUR", "value": 5}},
		{"priceType": "recurring", "price": {"unit": "EUR", "value": 30}, "tax": [{"taxCategory": "reduced"}]}]}}`
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
	assert.InDelta(t, 30, uc.price.Amount, 1e-9)
	assert.Equal(t, "reduced", uc.price.TaxCategory)
	assert.Equal(t, &domain.OneTimeFee{Amount: 99, Currency: "EUR", TaxCategory: "install"}, uc.price.OneTime)
}

// A fee that cannot be totalled with the recurring price (another currency, or none) is not
// replicated, and the sync warns once, naming the offering, instead of every reprice doing it.
func TestHandleCatalogEvent_DropsAFeeOutsideTheRecurringCurrencyWithOneWarning(t *testing.T) {
	for _, unit := range []string{"USD", ""} {
		out := &bytes.Buffer{}
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
		uc := &fakeUC{}
		payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a1", "productOfferingPrice": [
			{"priceType": "one_time", "price": {"unit": "` + unit + `", "value": 99}},
			{"priceType": "recurring", "price": {"unit": "EUR", "value": 30}}]}}`
		err := newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload))
		slog.SetDefault(prev)
		require.NoError(t, err)
		assert.InDelta(t, 30, uc.price.Amount, 1e-9)
		assert.Nil(t, uc.price.OneTime)
		assert.Equal(t, 1, strings.Count(out.String(), "level=WARN"), out.String())
		assert.Contains(t, out.String(), "00000000-0000-4000-8000-0000000000a1")
	}
}

func TestHandleCatalogEvent_NoFeeWithoutARecurringPrice(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a2", "productOfferingPrice": [{"priceType": "one_time", "price": {"unit": "EUR", "value": 99}}]}}`
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
	assert.InDelta(t, 99, uc.price.Amount, 1e-9) // today's behaviour: it is the unit price
	assert.Nil(t, uc.price.OneTime)
}

func TestHandleCatalogEvent_NoFeeWhenThereIsNoOneTimePrice(t *testing.T) {
	uc := &fakeUC{}
	payload := `{"productOffering": {"id": "00000000-0000-4000-8000-0000000000a2", "productOfferingPrice": [{"priceType": "recurring", "price": {"unit": "EUR", "value": 9}}]}}`
	require.NoError(t, newHandler(uc).HandleCatalogEvent(context.Background(), []byte(payload)))
	assert.Nil(t, uc.price.OneTime)
}
