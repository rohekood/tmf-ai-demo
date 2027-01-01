package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/adapter/gis"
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
	return usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), nil, false), reg, &stubRecords{}, legacy)
}

var ctx = context.Background()

func TestValidateRegistersAValidAddress(t *testing.T) {
	reg := newRegister()
	v, err := svc(reg, nil).Validate(ctx, domain.Address{Street: " Main St ", City: "Berlin"}, false)
	require.NoError(t, err)
	assert.Equal(t, domain.ResultSuccess, v.Result())
	assert.Equal(t, domain.Address{Street: "Main St", City: "Berlin"}, v.Address)
	assert.True(t, domain.IsAddressID(v.ID))

	got, err := svc(reg, nil).Retrieve(ctx, v.ID)
	require.NoError(t, err)
	assert.Equal(t, v.ID, got.ID)
	assert.Equal(t, v.Address, got.Address)

	again, err := svc(reg, nil).Validate(ctx, domain.Address{Street: "Main St", City: "Berlin"}, false)
	require.NoError(t, err)
	assert.Equal(t, v.ID, again.ID, "an address keeps its id")
}

func TestValidateRefusesAnInvalidAddressWithoutRegisteringIt(t *testing.T) {
	reg := newRegister()
	v, err := svc(reg, nil).Validate(ctx, domain.Address{City: "Berlin"}, false)
	require.NoError(t, err)
	assert.Equal(t, domain.ResultFail, v.Result())
	assert.Empty(t, v.ID)
	assert.Len(t, v.Failures, 1)
	assert.Zero(t, reg.calls)
}

func TestValidateReportsARegisterFailure(t *testing.T) {
	reg := newRegister()
	reg.err = errors.New("db down")
	_, err := svc(reg, nil).Validate(ctx, domain.Address{Street: "S", City: "Berlin"}, false)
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
	v, err := svc(reg, testCodec()).Validate(ctx, a, false)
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
	a, f, err := svc(newRegister(), nil).CheckFeasibility(ctx, domain.Address{Street: " S ", City: " Berlin "})
	require.NoError(t, err)
	assert.Equal(t, domain.Address{Street: "S", City: "Berlin"}, a)
	assert.True(t, f.Feasible)
	assert.Equal(t, domain.DefaultZone, f.Zone, "without a gazetteer a served address gets the default")

	_, f, err = svc(newRegister(), nil).CheckFeasibility(ctx, domain.Address{Street: "S", City: "Nowhere"})
	require.NoError(t, err)
	assert.Equal(t, domain.ReasonOutOfFootprint, f.Reason)
}

// fakeGazetteer answers from a map keyed by street; err fails every lookup and calls counts them.
type fakeGazetteer struct {
	byStreet map[string]domain.Coverage
	err      error
	calls    int
	last     domain.Address
	// ranges are the entries Ranges returns per street; rangesErr fails it, rangesCalls counts it.
	ranges      map[string][]domain.Range
	rangesErr   error
	rangesCalls int
}

func (g *fakeGazetteer) Ranges(_ context.Context, a domain.Address) ([]domain.Range, error) {
	g.rangesCalls++
	g.last = a
	return g.ranges[a.Street], g.rangesErr
}

func (g *fakeGazetteer) Lookup(_ context.Context, a domain.Address) (domain.Coverage, bool, error) {
	g.calls++
	g.last = a
	c, ok := g.byStreet[a.Street]
	return c, ok, g.err
}

func gazetteerSvc(g *fakeGazetteer, strict bool) *usecase.Address {
	return usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), g, strict), newRegister(), &stubRecords{}, nil)
}

func TestCheckFeasibilityTakesZoneAndTechnologyFromTheGazetteer(t *testing.T) {
	g := &fakeGazetteer{byStreet: map[string]domain.Coverage{"Main St": {Zone: "ZONE_B", Technology: "FTTH"}}}
	for _, strict := range []bool{false, true} {
		_, f, err := gazetteerSvc(g, strict).CheckFeasibility(ctx, domain.Address{Street: " Main St ", Number: "4", City: "Berlin"})
		require.NoError(t, err)
		assert.True(t, f.Feasible)
		assert.Equal(t, "ZONE_B", f.Zone)
		assert.Equal(t, "FTTH", f.Technology)
		assert.Equal(t, domain.Address{Street: "Main St", Number: "4", City: "Berlin"}, g.last, "the gazetteer sees the normalized address")
	}
}

func TestCheckFeasibilityFallsBackForAnAddressTheGazetteerLacks(t *testing.T) {
	g := &fakeGazetteer{}
	_, f, err := gazetteerSvc(g, false).CheckFeasibility(ctx, domain.Address{Street: "Side St", City: "Berlin"})
	require.NoError(t, err)
	assert.True(t, f.Feasible)
	assert.Equal(t, domain.Coverage{Zone: domain.DefaultZone, Technology: domain.DefaultTechnology}, domain.Coverage{Zone: f.Zone, Technology: f.Technology})

	_, f, err = gazetteerSvc(g, true).CheckFeasibility(ctx, domain.Address{Street: "Side St", City: "Berlin"})
	require.NoError(t, err)
	assert.Equal(t, domain.Feasibility{Reason: domain.ReasonOutOfFootprint}, f, "strict: no entry, no service")
}

func TestCheckFeasibilityAsksTheGazetteerOnlyAboutServedValidAddresses(t *testing.T) {
	g := &fakeGazetteer{}
	s := gazetteerSvc(g, true)
	_, f, err := s.CheckFeasibility(ctx, domain.Address{City: "Berlin"})
	require.NoError(t, err)
	assert.Equal(t, domain.ReasonInvalidAddress, f.Reason)
	_, f, err = s.CheckFeasibility(ctx, domain.Address{Street: "S", City: "Nowhere"})
	require.NoError(t, err)
	assert.Equal(t, domain.ReasonOutOfFootprint, f.Reason)
	assert.Zero(t, g.calls)
}

func TestCheckFeasibilityReportsAGazetteerFailure(t *testing.T) {
	g := &fakeGazetteer{err: errors.New("db down")}
	_, f, err := gazetteerSvc(g, false).CheckFeasibility(ctx, domain.Address{Street: "S", City: "Berlin"})
	assert.ErrorContains(t, err, "look up GIS: db down")
	assert.False(t, f.Feasible)
}

func rangedGazetteer() *fakeGazetteer {
	return &fakeGazetteer{ranges: map[string][]domain.Range{
		"Main St": {{From: 1, To: 99, Parity: "odd"}, {From: 2, To: 98, Parity: "even"}},
		"Whole":   {{Whole: true, Parity: "all"}, {From: 1, To: 9, Parity: "all"}},
	}}
}

func TestValidateIsPartialWithoutAHouseNumberTheGazetteerNeeds(t *testing.T) {
	reg := newRegister()
	s := usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), rangedGazetteer(), false), reg, &stubRecords{}, nil)
	v, err := s.Validate(ctx, domain.Address{Street: " Main St", City: "Berlin", Zip: "10115"}, false)
	require.NoError(t, err)
	assert.Equal(t, domain.ResultPartial, v.Result())
	assert.Equal(t, []domain.Failure{domain.MissingNumber}, v.Missing)
	assert.Empty(t, v.Alternatives, "alternatives are only listed when asked for")
	assert.Empty(t, v.ID, "a partial address gets no id")
	assert.Zero(t, reg.calls, "and is not registered")

	v, err = s.Validate(ctx, domain.Address{Street: "Main St", City: "Berlin", Zip: "10115"}, true)
	require.NoError(t, err)
	require.Len(t, v.Alternatives, 2)
	assert.Equal(t, domain.Address{Street: "Main St", Number: "1", City: "Berlin", Zip: "10115"}, v.Alternatives[0])
	assert.Equal(t, "2", v.Alternatives[1].Number)
	assert.Zero(t, reg.calls, "listing alternatives registers none of them")
}

func TestValidateIsNotPartialWhenNothingIsMissing(t *testing.T) {
	g := rangedGazetteer()
	s := usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), g, false), newRegister(), &stubRecords{}, nil)
	for name, a := range map[string]domain.Address{
		"numbered":           {Street: "Main St", Number: "7", City: "Berlin"},
		"whole street entry": {Street: "Whole", City: "Berlin"},
		"street not in the gazetteer (or no entries for the city)": {Street: "Elsewhere", City: "Munich"},
	} {
		t.Run(name, func(t *testing.T) {
			v, err := s.Validate(ctx, a, true)
			require.NoError(t, err)
			assert.Equal(t, domain.ResultSuccess, v.Result())
			assert.Empty(t, v.Alternatives)
			assert.True(t, domain.IsAddressID(v.ID))
		})
	}
	assert.Equal(t, 2, g.rangesCalls, "a numbered address never asks the gazetteer")

	// A failure of the address wins and asks nothing.
	g.rangesCalls = 0
	v, err := s.Validate(ctx, domain.Address{Street: "Main St"}, true)
	require.NoError(t, err)
	assert.Equal(t, domain.ResultFail, v.Result())
	assert.Zero(t, g.rangesCalls)

	// Without a gazetteer there is no partial result.
	v, err = svc(newRegister(), nil).Validate(ctx, domain.Address{Street: "Main St", City: "Berlin"}, true)
	require.NoError(t, err)
	assert.Equal(t, domain.ResultSuccess, v.Result())
}

func TestValidateReportsAGazetteerFailureWithoutTheAddress(t *testing.T) {
	g := &fakeGazetteer{rangesErr: errors.New("db down")}
	s := usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), g, false), newRegister(), &stubRecords{}, nil)
	_, err := s.Validate(ctx, domain.Address{Street: "Secretstrasse", City: "Hiddenstadt"}, true)
	assert.EqualError(t, err, "look up GIS: db down")
}

// Every sealed id opened is counted with one fixed log line that carries neither the id nor the
// address; a register id, an unknown id and an unopenable token are not counted.
func TestRetrieveCountsLegacyReadsWithoutTheAddress(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	reg := newRegister()
	a := domain.Address{Street: "Confidential Allee", Number: "7741", City: "Berlin"}
	legacy := testCodec().ID(a)
	got, err := svc(reg, testCodec()).Retrieve(ctx, legacy)
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(buf.String(), usecase.LegacyReadMessage))
	assert.NotContains(t, buf.String(), "Confidential")
	assert.NotContains(t, buf.String(), legacy)

	_, err = svc(reg, testCodec()).Retrieve(ctx, got.ID)
	require.NoError(t, err)
	_, err = svc(reg, testCodec()).Retrieve(ctx, "nope!")
	require.Error(t, err)
	assert.Equal(t, 1, strings.Count(buf.String(), usecase.LegacyReadMessage), "only sealed ids are counted")
}
