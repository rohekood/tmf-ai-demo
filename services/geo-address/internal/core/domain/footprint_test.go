package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"tmf/services/geo-address/internal/core/domain"
)

func TestAssess(t *testing.T) {
	fp := domain.NewFootprint([]string{" Nowhere ", "", "Atlantis"})

	ok := fp.Assess(domain.Address{Street: "Main St", City: "Berlin"})
	assert.Equal(t, domain.Feasibility{Feasible: true, Zone: "ZONE_A", Technology: "GPON"}, ok)

	for _, city := range []string{"Nowhere", "nowhere", "ATLANTIS"} {
		out := fp.Assess(domain.Address{Street: "Main St", City: city})
		assert.False(t, out.Feasible, city)
		assert.Equal(t, domain.ReasonOutOfFootprint, out.Reason)
		assert.Empty(t, out.Zone)
	}

	bad := fp.Assess(domain.Address{City: "Berlin"})
	assert.False(t, bad.Feasible)
	assert.Equal(t, domain.ReasonInvalidAddress, bad.Reason)
	assert.Equal(t, []domain.Failure{{Field: "street", Reason: "is required"}}, bad.Failures)
}

func TestEmptyFootprintServesEveryCity(t *testing.T) {
	assert.True(t, domain.NewFootprint(nil).Assess(domain.Address{Street: "S", City: "Nowhere"}).Feasible)
}

func TestServesLooksOnlyAtTheCity(t *testing.T) {
	fp := domain.NewFootprint([]string{"Nowhere"})
	assert.False(t, fp.Serves(domain.Address{City: "nowhere"}))
	assert.True(t, fp.Serves(domain.Address{City: "Berlin"}))
}
