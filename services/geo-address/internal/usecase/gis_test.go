package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/usecase"
)

// fakeGIS is a ports.GIS answering with fixed values and counting the questions.
type fakeGIS struct {
	answer domain.Serviceability
	err    error
	calls  int
}

func (g *fakeGIS) Coverage(context.Context, domain.Address) (domain.Serviceability, error) {
	g.calls++
	return g.answer, g.err
}

func (g *fakeGIS) StreetRanges(context.Context, domain.Address) ([]domain.Range, error) {
	g.calls++
	return nil, g.err
}

func gisSvc(g *fakeGIS) *usecase.Address { return usecase.New(g, newRegister(), &stubRecords{}, nil) }

var berlin = domain.Address{Street: "Main St", Number: "4", City: "Berlin"}

func TestCheckFeasibilityTakesTheAnswerOfTheGIS(t *testing.T) {
	g := &fakeGIS{answer: domain.Serviceability{Served: true, Zone: "Z9", Technology: "XGS"}}
	_, f, err := gisSvc(g).CheckFeasibility(ctx, berlin)
	require.NoError(t, err)
	assert.Equal(t, domain.Feasibility{Feasible: true, Zone: "Z9", Technology: "XGS"}, f)

	g.answer = domain.Serviceability{Reason: domain.ReasonOutOfFootprint}
	_, f, err = gisSvc(g).CheckFeasibility(ctx, berlin)
	require.NoError(t, err)
	assert.Equal(t, domain.Feasibility{Reason: domain.ReasonOutOfFootprint}, f)
}

func TestCheckFeasibilityReportsAnyOtherUnservedReasonAsOutOfFootprint(t *testing.T) {
	for _, reason := range []string{"", "NO_FIBRE_PLANNED"} {
		_, f, err := gisSvc(&fakeGIS{answer: domain.Serviceability{Reason: reason}}).CheckFeasibility(ctx, berlin)
		require.NoError(t, err)
		assert.Equal(t, domain.Feasibility{Reason: domain.ReasonOutOfFootprint}, f, "reason %q", reason)
	}
}

func TestCheckFeasibilityDoesNotAskTheGISAboutAnInvalidAddress(t *testing.T) {
	g := &fakeGIS{answer: domain.Serviceability{Served: true, Zone: "Z", Technology: "T"}}
	_, f, err := gisSvc(g).CheckFeasibility(ctx, domain.Address{City: "Berlin"})
	require.NoError(t, err)
	assert.Equal(t, domain.ReasonInvalidAddress, f.Reason)
	assert.NotEmpty(t, f.Failures)
	assert.Zero(t, g.calls)
}

func TestAGISFailureIsAnErrorNotAnAnswer(t *testing.T) {
	g := &fakeGIS{err: errors.New("gis down")}
	_, f, err := gisSvc(g).CheckFeasibility(ctx, berlin)
	assert.EqualError(t, err, "look up GIS: gis down")
	assert.False(t, f.Feasible)
	assert.Empty(t, f.Reason)

	_, err = gisSvc(g).Validate(ctx, domain.Address{Street: "Main St", City: "Berlin"}, false)
	assert.EqualError(t, err, "look up GIS: gis down")
}

func TestValidateAsksTheGISForRangesOnlyWithoutAHouseNumber(t *testing.T) {
	g := &fakeGIS{}
	_, err := gisSvc(g).Validate(ctx, berlin, false)
	require.NoError(t, err)
	assert.Zero(t, g.calls)
	_, err = gisSvc(g).Validate(ctx, domain.Address{Street: "Main St", City: "Berlin"}, false)
	require.NoError(t, err)
	assert.Equal(t, 1, g.calls)
}

func TestCheckFeasibilityLogsTheCollapsedReasonButNotTheAddress(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	_, _, err := gisSvc(&fakeGIS{answer: domain.Serviceability{Reason: "CAPACITY_EXHAUSTED"}}).CheckFeasibility(ctx, berlin)
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "level=WARN")
	assert.Contains(t, buf.String(), "CAPACITY_EXHAUSTED")
	assert.NotContains(t, buf.String(), "Main St")
	assert.NotContains(t, buf.String(), "Berlin")

	buf.Reset()
	_, _, err = gisSvc(&fakeGIS{answer: domain.Serviceability{Reason: domain.ReasonOutOfFootprint}}).CheckFeasibility(ctx, berlin)
	require.NoError(t, err)
	assert.Empty(t, buf.String(), "the contract's own reason is not logged")
}
