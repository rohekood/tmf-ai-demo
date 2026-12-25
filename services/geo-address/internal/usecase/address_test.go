package usecase_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

func testCodec() domain.IDCodec {
	c, err := domain.NewIDCodec([]byte("test-secret-0123456789"))
	if err != nil {
		panic(err)
	}
	return c
}

func svc() *usecase.Address {
	return usecase.New(domain.NewFootprint([]string{"Nowhere"}), testCodec())
}

func TestValidateGivesAValidAddressItsID(t *testing.T) {
	v := svc().Validate(domain.Address{Street: " Main St ", City: "Berlin"})
	assert.True(t, v.Valid())
	assert.Equal(t, domain.Address{Street: "Main St", City: "Berlin"}, v.Address)
	assert.NotEmpty(t, v.ID)

	got, err := svc().Retrieve(v.ID)
	require.NoError(t, err)
	assert.Equal(t, v.Address, got)
}

func TestValidateRefusesAnInvalidAddress(t *testing.T) {
	v := svc().Validate(domain.Address{City: "Berlin"})
	assert.False(t, v.Valid())
	assert.Empty(t, v.ID)
	assert.Len(t, v.Failures, 1)
}

func TestRetrieveUnknownID(t *testing.T) {
	_, err := svc().Retrieve("nope!")
	assert.ErrorIs(t, err, domain.ErrUnknownAddress)
}

func TestCheckFeasibilityNormalizesAndAssesses(t *testing.T) {
	a, f := svc().CheckFeasibility(domain.Address{Street: " S ", City: " Berlin "})
	assert.Equal(t, domain.Address{Street: "S", City: "Berlin"}, a)
	assert.True(t, f.Feasible)

	_, f = svc().CheckFeasibility(domain.Address{Street: "S", City: "Nowhere"})
	assert.Equal(t, domain.ReasonOutOfFootprint, f.Reason)
}
