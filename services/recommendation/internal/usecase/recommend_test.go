package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/core/domain"
	"tmf/services/recommendation/internal/usecase"
)

type fakes struct {
	cust       domain.Customer
	custErr    error
	owned      []string
	ownedErr   error
	offers     []domain.Offering
	offersErr  error
	ownedCalls int
	offerCalls int
}

func (f *fakes) Customer(context.Context, string) (domain.Customer, error) { return f.cust, f.custErr }
func (f *fakes) HeldOfferings(context.Context, string) ([]string, error) {
	f.ownedCalls++
	return f.owned, f.ownedErr
}
func (f *fakes) Offerings(context.Context) ([]domain.Offering, error) {
	f.offerCalls++
	return f.offers, f.offersErr
}

func newFakes() *fakes {
	return &fakes{
		cust:  domain.Customer{ID: "c1", Tier: "Standard", Status: "Active"},
		owned: []string{"a"},
		offers: []domain.Offering{
			{ID: "a", Categories: []string{"Fiber"}, Recurring: 10, Currency: "EUR", Priced: true, Available: true},
			{ID: "b", Categories: []string{"Fiber"}, Recurring: 20, Currency: "EUR", Priced: true, Available: true},
		},
	}
}

func (f *fakes) svc() *usecase.Service { return usecase.New(f, f, f) }

func TestRecommendAppliesTheRules(t *testing.T) {
	items, err := newFakes().svc().Recommend(context.Background(), "c1", 5)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "b", items[0].Offering.ID)
	assert.Equal(t, domain.RuleNextTier, items[0].Rule)
}

func TestUnknownCustomerFailsBeforeOtherReads(t *testing.T) {
	f := newFakes()
	f.custErr = domain.ErrCustomerNotFound
	_, err := f.svc().Recommend(context.Background(), "c1", 5)
	assert.ErrorIs(t, err, domain.ErrCustomerNotFound)
	assert.Zero(t, f.ownedCalls+f.offerCalls)
}

func TestFailedReadsFailTheCall(t *testing.T) {
	boom := errors.New("boom")
	f := newFakes()
	f.ownedErr = boom
	_, err := f.svc().Recommend(context.Background(), "c1", 5)
	assert.ErrorIs(t, err, boom)
	assert.Zero(t, f.offerCalls)

	f = newFakes()
	f.offersErr = boom
	_, err = f.svc().Recommend(context.Background(), "c1", 5)
	assert.ErrorIs(t, err, boom)
}

type fakeRanker struct {
	ids   []string
	err   error
	req   domain.RankRequest
	wait  bool
	calls int
}

func (r *fakeRanker) Rank(ctx context.Context, req domain.RankRequest) ([]string, error) {
	r.calls++
	r.req = req
	if r.wait {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return r.ids, r.err
}

// rankFakes: the customer holds access "a" and no device, so the rules give the up-sell "b" then
// the device "r".
func rankFakes() *fakes {
	f := newFakes()
	f.offers = append(f.offers, domain.Offering{ID: "r", Categories: []string{"Devices"}, Recurring: 5, Currency: "EUR", Priced: true, Available: true})
	return f
}

func ids(items []domain.Item) []string {
	var out []string
	for _, it := range items {
		out = append(out, it.Offering.ID)
	}
	return out
}

func rankedSvc(f *fakes, r *fakeRanker) *usecase.Service {
	return usecase.New(f, f, f, usecase.WithRanker(r, time.Second))
}

func TestRankerReordersTheCandidatesAndLimitAppliesAfter(t *testing.T) {
	f := rankFakes()
	r := &fakeRanker{ids: []string{"r", "b"}}
	items, err := rankedSvc(f, r).Recommend(context.Background(), "c1", 5)
	require.NoError(t, err)
	assert.Equal(t, []string{"r", "b"}, ids(items))
	assert.Equal(t, "Standard", r.req.Tier)
	assert.Len(t, r.req.Candidates, 2)

	items, err = rankedSvc(f, r).Recommend(context.Background(), "c1", 1)
	require.NoError(t, err)
	assert.Equal(t, []string{"r"}, ids(items), "the ranker's first choice survives the limit")
}

func TestRankerFailuresKeepTheRuleOrder(t *testing.T) {
	cases := map[string]*fakeRanker{
		"error":       {err: errors.New("model down")},
		"unknown id":  {ids: []string{"r", "ghost"}},
		"duplicate":   {ids: []string{"r", "r"}},
		"timeout":     {wait: true},
		"empty order": {ids: nil},
	}
	for name, r := range cases {
		svc := usecase.New(rankFakes(), rankFakes(), rankFakes(), usecase.WithRanker(r, 20*time.Millisecond))
		items, err := svc.Recommend(context.Background(), "c1", 5)
		require.NoError(t, err, name)
		assert.Equal(t, []string{"b", "r"}, ids(items), name)
	}
}

func TestRankerIsNotCalledForFewerThanTwoCandidates(t *testing.T) {
	f := newFakes() // one candidate
	r := &fakeRanker{err: errors.New("must not be called")}
	items, err := rankedSvc(f, r).Recommend(context.Background(), "c1", 5)
	require.NoError(t, err)
	assert.Equal(t, []string{"b"}, ids(items))
	assert.Empty(t, r.req.Candidates)
}

func TestRankerNeverAddsWhatTheRulesDidNot(t *testing.T) {
	f := rankFakes()
	f.cust.Status = "Suspended"
	items, err := rankedSvc(f, &fakeRanker{ids: []string{"r", "b", "a"}}).Recommend(context.Background(), "c1", 5)
	require.NoError(t, err)
	assert.Empty(t, items)
}

func TestRankerWithALimitBelowOneReturnsNothing(t *testing.T) {
	for _, limit := range []int{0, -1, -5} {
		r := &fakeRanker{ids: []string{"r", "b"}}
		items, err := rankedSvc(rankFakes(), r).Recommend(context.Background(), "c1", limit)
		require.NoError(t, err, limit)
		assert.Empty(t, items, limit)
		assert.Zero(t, r.calls, "no ranker call for a request that returns nothing, limit %d", limit)
	}
}
