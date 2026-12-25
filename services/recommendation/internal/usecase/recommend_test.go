package usecase_test

import (
	"context"
	"errors"
	"testing"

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
