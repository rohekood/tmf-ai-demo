package usecase_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/adapter/gis"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

// stubRecords is a ports.Records that echoes what it is given, or fails with err; it remembers the
// last filter.
type stubRecords struct {
	err    error
	filter domain.CheckFilter
}

func (s *stubRecords) SaveValidation(_ context.Context, v domain.Validation) (domain.Validation, error) {
	v.ID = "v1"
	return v, s.err
}

func (s *stubRecords) FindValidation(context.Context, string) (domain.Validation, error) {
	return domain.Validation{ID: "v1"}, s.err
}

func (s *stubRecords) SaveCheck(_ context.Context, c domain.Check) (domain.Check, error) {
	c.ID = "c1"
	return c, s.err
}

func (s *stubRecords) FindCheck(context.Context, string) (domain.Check, error) {
	return domain.Check{ID: "c1"}, s.err
}

func (s *stubRecords) ListChecks(_ context.Context, f domain.CheckFilter) ([]domain.Check, int, error) {
	s.filter = f
	return []domain.Check{{ID: "c1"}}, 7, s.err
}

func recordsSvc(r *stubRecords) *usecase.Address {
	return usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), nil, false), newRegister(), r, nil)
}

func TestStoredRecordsPassThrough(t *testing.T) {
	r := &stubRecords{}
	s := recordsSvc(r)

	v, err := s.SaveValidation(ctx, domain.Validation{Result: "fail"})
	require.NoError(t, err)
	assert.Equal(t, domain.Validation{ID: "v1", Result: "fail"}, v)
	got, err := s.GetValidation(ctx, "v1")
	require.NoError(t, err)
	assert.Equal(t, "v1", got.ID)

	c, err := s.SaveCheck(ctx, domain.Check{State: "done"})
	require.NoError(t, err)
	assert.Equal(t, domain.Check{ID: "c1", State: "done"}, c)
	gotC, err := s.GetCheck(ctx, "c1")
	require.NoError(t, err)
	assert.Equal(t, "c1", gotC.ID)

	f := domain.CheckFilter{SpecificationID: "S", Limit: 5, Offset: 1}
	list, total, err := s.ListChecks(ctx, f)
	require.NoError(t, err)
	assert.Equal(t, f, r.filter)
	assert.Equal(t, 7, total)
	assert.Len(t, list, 1)
}

func TestStoredRecordsFailures(t *testing.T) {
	s := recordsSvc(&stubRecords{err: errors.New("db down")})
	_, err := s.SaveValidation(ctx, domain.Validation{})
	assert.ErrorContains(t, err, "save validation: db down")
	_, err = s.SaveCheck(ctx, domain.Check{})
	assert.ErrorContains(t, err, "save check: db down")
	_, err = s.GetValidation(ctx, "x")
	assert.EqualError(t, err, "db down")
	_, err = s.GetCheck(ctx, "x")
	assert.EqualError(t, err, "db down")
	_, _, err = s.ListChecks(ctx, domain.CheckFilter{})
	assert.EqualError(t, err, "db down")
}

func specSvc(g *fakeGazetteer) *usecase.Address {
	return usecase.New(gis.NewStandIn(domain.NewFootprint([]string{"Nowhere"}), g, false), newRegister(), &stubRecords{}, nil,
		usecase.WithSpecTechnologies(domain.SpecTechnologies{"CFS_HSI": {"GPON", "FTTH"}, "CFS_DSL": {"VDSL"}}))
}

func TestAssessServiceChecksTheTechnologyAgainstTheSpecification(t *testing.T) {
	g := &fakeGazetteer{byStreet: map[string]domain.Coverage{"Copper St": {Zone: "ZONE_C", Technology: "VDSL"}}}
	s := specSvc(g)
	fibre := domain.Address{Street: "Main St", City: "Berlin"}
	copper := domain.Address{Street: "Copper St", City: "Berlin"}

	for name, tc := range map[string]struct {
		spec     string
		a        domain.Address
		feasible bool
		reason   string
		tech     string
	}{
		"fibre, fibre spec":     {"CFS_HSI", fibre, true, "", "GPON"},
		"fibre, copper spec":    {"CFS_DSL", fibre, false, domain.ReasonTechnologyUnavailable, ""},
		"copper, fibre spec":    {"CFS_HSI", copper, false, domain.ReasonTechnologyUnavailable, ""},
		"copper, copper spec":   {"CFS_DSL", copper, true, "", "VDSL"},
		"unlisted spec":         {"CFS_OTHER", copper, true, "", "VDSL"},
		"no spec":               {"", copper, true, "", "VDSL"},
		"out of footprint wins": {"CFS_DSL", domain.Address{Street: "S", City: "Nowhere"}, false, domain.ReasonOutOfFootprint, ""},
		"invalid wins":          {"CFS_DSL", domain.Address{City: "Berlin"}, false, domain.ReasonInvalidAddress, ""},
	} {
		t.Run(name, func(t *testing.T) {
			_, f, err := s.AssessService(ctx, tc.spec, tc.a)
			require.NoError(t, err)
			assert.Equal(t, tc.feasible, f.Feasible)
			assert.Equal(t, tc.reason, f.Reason)
			assert.Equal(t, tc.tech, f.Technology)
		})
	}
}

func TestAssessServiceReportsAGazetteerFailureAndNormalizes(t *testing.T) {
	_, _, err := specSvc(&fakeGazetteer{err: errors.New("db down")}).AssessService(ctx, "CFS_HSI", domain.Address{Street: "S", City: "Berlin"})
	assert.ErrorContains(t, err, "db down")

	a, _, err := specSvc(&fakeGazetteer{}).AssessService(ctx, "CFS_HSI", domain.Address{Street: " S ", City: "Berlin"})
	require.NoError(t, err)
	assert.Equal(t, "S", a.Street)
}
