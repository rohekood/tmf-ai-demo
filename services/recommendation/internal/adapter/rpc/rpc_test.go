package rpc_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/adapter/rpc"
	"tmf/services/recommendation/internal/core/domain"
)

type call struct {
	exchange, key string
	payload       any
}

// fakeRequester answers by routing key and records the calls.
type fakeRequester struct {
	replies map[string]string
	errs    map[string]error
	calls   []call
}

func (f *fakeRequester) RequestToExchange(ctx context.Context, exchange, key string, payload any) ([]byte, error) {
	if _, ok := ctx.Deadline(); !ok {
		panic("the query must carry a deadline")
	}
	f.calls = append(f.calls, call{exchange, key, payload})
	if err := f.errs[key]; err != nil {
		return nil, err
	}
	return []byte(f.replies[key]), nil
}

var now = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

const categories = `[{"id":"c-int","name":"Internet"},{"id":"c-fib","name":"Fiber"},{"id":"c-dev","name":"Devices"}]`

func TestOfferingsMapsAvailabilityCategoriesAndPrice(t *testing.T) {
	f := &fakeRequester{replies: map[string]string{
		"query.catalog.category.list": categories,
		"query.catalog.offering.list": `[
		 {"id":"o1","name":"Fiber 1000","lifecycleStatus":"Active","isSellable":true,"categoryIds":["c-int","c-fib","gone"],
		  "productOfferingPrice":[{"priceType":"one_time","price":{"value":99,"unit":"EUR"}},{"priceType":"recurring","price":{"value":49.9,"unit":"EUR"}}]},
		 {"id":"o2","name":"One time only","lifecycleStatus":"Active","isSellable":true,"productOfferingPrice":[{"priceType":"one_time","price":{"value":5,"unit":"USD"}}]},
		 {"id":"o3","name":"No price","lifecycleStatus":"Active","isSellable":true},
		 {"id":"o4","name":"Draft","lifecycleStatus":"Draft","isSellable":true},
		 {"id":"o5","name":"Not sellable","lifecycleStatus":"Active","isSellable":false},
		 {"id":"o6","name":"Not yet","lifecycleStatus":"Active","isSellable":true,"validFor":{"startDateTime":"2026-06-02T00:00:00Z"}},
		 {"id":"o7","name":"Expired","lifecycleStatus":"Active","isSellable":true,"validFor":{"endDateTime":"2026-06-01T12:00:00Z"}},
		 {"id":"o8","name":"In window","lifecycleStatus":"Active","isSellable":true,"validFor":{"startDateTime":"2026-06-01T12:00:00Z","endDateTime":"2026-07-01T00:00:00Z"}}
		]`,
	}}
	got, err := rpc.NewCatalog(f, func() time.Time { return now }).Offerings(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 8)

	assert.Equal(t, domain.Offering{ID: "o1", Name: "Fiber 1000", Categories: []string{"Internet", "Fiber"}, Recurring: 49.9, Currency: "EUR", Priced: true, Available: true}, got[0])
	assert.Equal(t, 5.0, got[1].Recurring)
	assert.Equal(t, "USD", got[1].Currency)
	assert.True(t, got[0].Priced)
	assert.True(t, got[1].Priced)
	assert.Zero(t, got[2].Recurring)
	assert.Empty(t, got[2].Currency)
	assert.False(t, got[2].Priced, "no price entry is unpriced, not a price of 0")
	avail := make([]bool, len(got))
	for i, o := range got {
		avail[i] = o.Available
	}
	assert.Equal(t, []bool{true, true, true, false, false, false, false, true}, avail)

	require.Len(t, f.calls, 2)
	assert.Equal(t, call{"catalog_events", "query.catalog.offering.list", struct{}{}}, f.calls[0])
	assert.Equal(t, "query.catalog.category.list", f.calls[1].key)
}

func TestOfferingsFailures(t *testing.T) {
	ok := map[string]string{"query.catalog.offering.list": `[]`, "query.catalog.category.list": categories}
	for name, f := range map[string]*fakeRequester{
		"offering transport":  {replies: ok, errs: map[string]error{"query.catalog.offering.list": errors.New("timeout")}},
		"category transport":  {replies: ok, errs: map[string]error{"query.catalog.category.list": errors.New("timeout")}},
		"offering error body": {replies: map[string]string{"query.catalog.offering.list": ` {"error":"internal error","code":"INTERNAL"}`, "query.catalog.category.list": categories}},
		"category garbage":    {replies: map[string]string{"query.catalog.offering.list": `[]`, "query.catalog.category.list": `not json`}},
		"offering wrong type": {replies: map[string]string{"query.catalog.offering.list": `{"foo":1}`, "query.catalog.category.list": categories}},
		"empty reply":         {replies: map[string]string{"query.catalog.offering.list": ``, "query.catalog.category.list": categories}},
	} {
		_, err := rpc.NewCatalog(f, time.Now).Offerings(context.Background())
		assert.ErrorIs(t, err, domain.ErrDependency, name)
	}
}

func TestCustomerReadsTierAndStatus(t *testing.T) {
	f := &fakeRequester{replies: map[string]string{"query.customer.get": `{"id":"c1","tier":"VIP","segment":"Residential","status":"Active"}`}}
	got, err := rpc.NewCustomers(f).Customer(context.Background(), "c1")
	require.NoError(t, err)
	assert.Equal(t, domain.Customer{ID: "c1", Tier: "VIP", Status: "Active"}, got)
	assert.Equal(t, call{"customer.events", "query.customer.get", map[string]string{"customerId": "c1"}}, f.calls[0])
}

func TestCustomerNotFoundAndFailures(t *testing.T) {
	f := &fakeRequester{replies: map[string]string{"query.customer.get": `{"error":"customer not found","code":"NOT_FOUND"}`}}
	_, err := rpc.NewCustomers(f).Customer(context.Background(), "nope")
	assert.ErrorIs(t, err, domain.ErrCustomerNotFound)

	for name, f := range map[string]*fakeRequester{
		"internal":  {replies: map[string]string{"query.customer.get": `{"error":"internal error","code":"INTERNAL"}`}},
		"transport": {errs: map[string]error{"query.customer.get": errors.New("no route")}},
		"garbage":   {replies: map[string]string{"query.customer.get": `[1]`}},
	} {
		_, err := rpc.NewCustomers(f).Customer(context.Background(), "c1")
		require.ErrorIs(t, err, domain.ErrDependency, name)
		assert.NotErrorIs(t, err, domain.ErrCustomerNotFound, name)
	}
}

func TestErrorReplyMessageIsNotCarried(t *testing.T) {
	f := &fakeRequester{replies: map[string]string{"query.customer.get": `{"error":"secret detail","code":"INTERNAL"}`}}
	_, err := rpc.NewCustomers(f).Customer(context.Background(), "c1")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret detail")
	assert.Contains(t, err.Error(), "INTERNAL")
}

func TestAnObjectWithoutAnErrorFieldIsDecodedNormally(t *testing.T) {
	f := &fakeRequester{replies: map[string]string{"query.customer.get": `{"id":"c9","tier":"Standard","status":"Closed"}`}}
	got, err := rpc.NewCustomers(f).Customer(context.Background(), "c9")
	require.NoError(t, err)
	assert.Equal(t, "Closed", got.Status)
}

func TestAZeroPriceEntryIsPricedButAMissingOneIsNot(t *testing.T) {
	f := &fakeRequester{replies: map[string]string{
		"query.catalog.category.list": categories,
		"query.catalog.offering.list": `[
		 {"id":"free","lifecycleStatus":"Active","isSellable":true,"productOfferingPrice":[{"priceType":"recurring","price":{"value":0,"unit":"EUR"}}]},
		 {"id":"none","lifecycleStatus":"Active","isSellable":true,"productOfferingPrice":[]}
		]`,
	}}
	got, err := rpc.NewCatalog(f, time.Now).Offerings(context.Background())
	require.NoError(t, err)
	assert.True(t, got[0].Priced)
	assert.False(t, got[1].Priced)
}
