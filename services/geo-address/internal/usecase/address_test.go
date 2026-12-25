package usecase_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

func testCodec() *domain.IDCodec {
	c, err := domain.NewIDCodec([]byte("test-secret-0123456789"))
	if err != nil {
		panic(err)
	}
	return &c
}

// memRegister is an in-memory ports.Register; err fails every call, and calls counts them.
type memRegister struct {
	byAddress map[domain.Address]string
	byID      map[string]domain.Address
	err       error
	calls     int
}

func newRegister() *memRegister {
	return &memRegister{byAddress: map[domain.Address]string{}, byID: map[string]domain.Address{}}
}

func (m *memRegister) Register(_ context.Context, a domain.Address) (string, error) {
	m.calls++
	if m.err != nil {
		return "", m.err
	}
	if id, ok := m.byAddress[a]; ok {
		return id, nil
	}
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", len(m.byID)+1)
	m.byAddress[a], m.byID[id] = id, a
	return id, nil
}

func (m *memRegister) Find(_ context.Context, id string) (domain.Address, error) {
	m.calls++
	if m.err != nil {
		return domain.Address{}, m.err
	}
	a, ok := m.byID[id]
	if !ok {
		return domain.Address{}, domain.ErrUnknownAddress
	}
	return a, nil
}

func svc(reg *memRegister, legacy *domain.IDCodec) *usecase.Address {
	return usecase.New(domain.NewFootprint([]string{"Nowhere"}), reg, legacy)
}

var ctx = context.Background()

func TestValidateRegistersAValidAddress(t *testing.T) {
	reg := newRegister()
	v, err := svc(reg, nil).Validate(ctx, domain.Address{Street: " Main St ", City: "Berlin"})
	require.NoError(t, err)
	assert.True(t, v.Valid())
	assert.Equal(t, domain.Address{Street: "Main St", City: "Berlin"}, v.Address)
	assert.True(t, domain.IsAddressID(v.ID))

	got, err := svc(reg, nil).Retrieve(ctx, v.ID)
	require.NoError(t, err)
	assert.Equal(t, v.ID, got.ID)
	assert.Equal(t, v.Address, got.Address)

	again, err := svc(reg, nil).Validate(ctx, domain.Address{Street: "Main St", City: "Berlin"})
	require.NoError(t, err)
	assert.Equal(t, v.ID, again.ID, "an address keeps its id")
}

func TestValidateRefusesAnInvalidAddressWithoutRegisteringIt(t *testing.T) {
	reg := newRegister()
	v, err := svc(reg, nil).Validate(ctx, domain.Address{City: "Berlin"})
	require.NoError(t, err)
	assert.False(t, v.Valid())
	assert.Empty(t, v.ID)
	assert.Len(t, v.Failures, 1)
	assert.Zero(t, reg.calls)
}

func TestValidateReportsARegisterFailure(t *testing.T) {
	reg := newRegister()
	reg.err = errors.New("db down")
	_, err := svc(reg, nil).Validate(ctx, domain.Address{Street: "S", City: "Berlin"})
	assert.ErrorContains(t, err, "register address: db down")
}

func TestRetrieveUnknownIDs(t *testing.T) {
	reg := newRegister()
	for _, id := range []string{"nope!", "", "00000000-0000-4000-8000-000000000009"} {
		_, err := svc(reg, testCodec()).Retrieve(ctx, id)
		assert.ErrorIs(t, err, domain.ErrUnknownAddress, id)
	}
	_, err := svc(reg, nil).Retrieve(ctx, testCodec().ID(domain.Address{Street: "S", City: "Berlin"}))
	assert.ErrorIs(t, err, domain.ErrUnknownAddress, "without a legacy codec a sealed id is unknown")
	assert.Empty(t, reg.byAddress, "nothing was registered")
}

func TestRetrieveReportsARegisterFailure(t *testing.T) {
	reg := newRegister()
	reg.err = errors.New("db down")
	_, err := svc(reg, nil).Retrieve(ctx, "00000000-0000-4000-8000-000000000001")
	assert.EqualError(t, err, "db down")
}

// A sealed id from before the register resolves by registering the address it carries; the same
// address validated later has that same register id.
func TestRetrieveALegacyIDRegistersItsAddress(t *testing.T) {
	reg := newRegister()
	a := domain.Address{Street: "Main St", Number: "1", City: "Berlin"}
	legacy := testCodec().ID(a)

	got, err := svc(reg, testCodec()).Retrieve(ctx, legacy)
	require.NoError(t, err)
	assert.Equal(t, a, got.Address)
	assert.True(t, domain.IsAddressID(got.ID))
	assert.NotEqual(t, legacy, got.ID)

	again, err := svc(reg, testCodec()).Retrieve(ctx, legacy)
	require.NoError(t, err)
	assert.Equal(t, got, again)
	v, err := svc(reg, testCodec()).Validate(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, got.ID, v.ID)
}

func TestRetrieveALegacyIDReportsARegisterFailure(t *testing.T) {
	reg := newRegister()
	reg.err = errors.New("db down")
	_, err := svc(reg, testCodec()).Retrieve(ctx, testCodec().ID(domain.Address{Street: "S", City: "Berlin"}))
	assert.ErrorContains(t, err, "register legacy address: db down")
	assert.NotErrorIs(t, err, domain.ErrUnknownAddress)
}

func TestCheckFeasibilityNormalizesAndAssesses(t *testing.T) {
	a, f := svc(newRegister(), nil).CheckFeasibility(domain.Address{Street: " S ", City: " Berlin "})
	assert.Equal(t, domain.Address{Street: "S", City: "Berlin"}, a)
	assert.True(t, f.Feasible)

	_, f = svc(newRegister(), nil).CheckFeasibility(domain.Address{Street: "S", City: "Nowhere"})
	assert.Equal(t, domain.ReasonOutOfFootprint, f.Reason)
}
