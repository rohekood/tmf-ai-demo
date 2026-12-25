package rpc_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/product-configurator/internal/adapter/rpc"
	"tmf/services/product-configurator/internal/core/domain"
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

func TestOfferingsMapsAvailabilityAndCategories(t *testing.T) {
	f := &fakeRequester{replies: map[string]string{
		"query.catalog.category.list": categories,
		"query.catalog.offering.list": `[
		 {"id":"o1","name":"Fiber 1000","lifecycleStatus":"Active","isSellable":true,"categoryIds":["c-int","c-fib","gone"]},
		 {"id":"o2","name":"Draft","lifecycleStatus":"Draft","isSellable":true},
		 {"id":"o3","name":"Not sellable","lifecycleStatus":"Active","isSellable":false},
		 {"id":"o4","name":"Not yet","lifecycleStatus":"Active","isSellable":true,"validFor":{"startDateTime":"2026-06-02T00:00:00Z"}},
		 {"id":"o5","name":"Expired","lifecycleStatus":"Active","isSellable":true,"validFor":{"endDateTime":"2026-06-01T12:00:00Z"}},
		 {"id":"o6","name":"In window","lifecycleStatus":"Active","isSellable":true,"validFor":{"startDateTime":"2026-06-01T12:00:00Z","endDateTime":"2026-07-01T00:00:00Z"}}
		]`,
	}}
	got, err := rpc.NewCatalog(f, func() time.Time { return now }).Offerings(context.Background())
	require.NoError(t, err)
	require.Len(t, got, 6)
	assert.Equal(t, domain.Offering{ID: "o1", Name: "Fiber 1000", Categories: []string{"Internet", "Fiber"}, Available: true}, got[0], "an unknown category id is dropped")
	avail := make([]bool, len(got))
	for i, o := range got {
		avail[i] = o.Available
	}
	assert.Equal(t, []bool{true, false, false, false, false, true}, avail)

	require.Len(t, f.calls, 2)
	assert.Equal(t, call{"catalog_events", "query.catalog.offering.list", struct{}{}}, f.calls[0])
	assert.Equal(t, call{"catalog_events", "query.catalog.category.list", struct{}{}}, f.calls[1])
}

func TestOfferingsFailuresAreDependencyErrors(t *testing.T) {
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

func TestErrorReplyMessageIsNotCarried(t *testing.T) {
	f := &fakeRequester{replies: map[string]string{"query.catalog.offering.list": `{"error":"secret detail","code":"INTERNAL"}`}}
	_, err := rpc.NewCatalog(f, time.Now).Offerings(context.Background())
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret detail")
	assert.Contains(t, err.Error(), "INTERNAL")
}
