package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/core/domain"
)

func items(ids ...string) []domain.Item {
	out := make([]domain.Item, len(ids))
	for i, id := range ids {
		out[i] = domain.Item{Offering: domain.Offering{ID: id}}
	}
	return out
}

func idsOf(its []domain.Item) []string {
	var out []string
	for _, it := range its {
		out = append(out, it.Offering.ID)
	}
	return out
}

func TestReorder(t *testing.T) {
	got, err := domain.Reorder(items("a", "b", "c"), []string{"c", "a", "b"})
	require.NoError(t, err)
	assert.Equal(t, []string{"c", "a", "b"}, idsOf(got))

	got, err = domain.Reorder(items("a", "b", "c"), []string{"c"})
	require.NoError(t, err)
	assert.Equal(t, []string{"c", "a", "b"}, idsOf(got), "left-out items keep their rule order after the ranked ones")

	_, err = domain.Reorder(items("a", "b"), []string{"a", "zzz"})
	assert.ErrorIs(t, err, domain.ErrBadRanking)
	_, err = domain.Reorder(items("a", "b"), []string{"a", "a"})
	assert.ErrorIs(t, err, domain.ErrBadRanking)
}

func TestNewRankRequestCarriesNoCustomerIdentity(t *testing.T) {
	in := domain.Input{
		Customer: domain.Customer{ID: "cust-secret", Tier: "VIP", Status: "Active"},
		Owned:    []string{"a", "d"},
		Catalog: []domain.Offering{
			{ID: "a", Categories: []string{"Fiber", "Internet"}},
			{ID: "d", Categories: []string{"Fiber"}},
			{ID: "r", Name: "Router", Categories: []string{"Devices"}, Recurring: 4.9, Currency: "EUR"},
		},
	}
	req := domain.NewRankRequest(in, []domain.Item{{Offering: in.Catalog[2], Type: domain.TypeCrossSell, Rule: domain.RuleDevice}})
	assert.Equal(t, "VIP", req.Tier)
	assert.Equal(t, []string{"Fiber", "Internet"}, req.HeldCategories)
	assert.Equal(t, []domain.RankCandidate{{ID: "r", Categories: []string{"Devices"}, Type: "cross-sell", Rule: domain.RuleDevice, Price: 4.9, Currency: "EUR"}}, req.Candidates)
}
