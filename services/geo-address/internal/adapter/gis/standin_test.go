package gis_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/geo-address/internal/adapter/gis"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports/giscontract"
)

// table is an in-memory gazetteer honouring the context, like the PostgreSQL one does.
type table struct {
	coverage map[string]domain.Coverage
	ranges   map[string][]domain.Range
	err      error
}

func (g table) Lookup(ctx context.Context, a domain.Address) (domain.Coverage, bool, error) {
	if err := ctx.Err(); err != nil {
		return domain.Coverage{}, false, err
	}
	c, ok := g.coverage[a.Street]
	return c, ok, g.err
}

func (g table) Ranges(ctx context.Context, a domain.Address) ([]domain.Range, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return g.ranges[a.Street], g.err
}

var (
	ctx       = context.Background()
	footprint = domain.NewFootprint([]string{"Nowhere"})
	berlin    = domain.Address{Street: "Main St", Number: "4", City: "Berlin"}
	gaz       = table{
		coverage: map[string]domain.Coverage{"Main St": {Zone: "ZONE_B", Technology: "FTTH"}},
		ranges:   map[string][]domain.Range{"Main St": {{From: 2, To: 98, Parity: domain.ParityEven}}},
	}
)

func TestStandInPassesTheGISContract(t *testing.T) {
	giscontract.Run(t, gis.NewStandIn(footprint, gaz, false), giscontract.Fixture{
		Served:        berlin,
		Unserved:      domain.Address{Street: "Main St", Number: "4", City: "Nowhere"},
		Ranged:        domain.Address{Street: "Main St", City: "Berlin"},
		UnknownStreet: domain.Address{Street: "Side St", City: "Berlin"},
	})
}

func TestStandInCoverage(t *testing.T) {
	side := domain.Address{Street: "Side St", Number: "1", City: "Berlin"}
	nowhere := domain.Address{Street: "Main St", Number: "4", City: "Nowhere"}
	unserved := domain.Serviceability{Reason: domain.ReasonOutOfFootprint}
	def := domain.Serviceability{Served: true, Zone: domain.DefaultZone, Technology: domain.DefaultTechnology}

	for name, tc := range map[string]struct {
		g      *gis.StandIn
		a      domain.Address
		want   domain.Serviceability
		errMsg string
	}{
		"gazetteer entry":               {gis.NewStandIn(footprint, gaz, false), berlin, domain.Serviceability{Served: true, Zone: "ZONE_B", Technology: "FTTH"}, ""},
		"gazetteer entry, strict":       {gis.NewStandIn(footprint, gaz, true), berlin, domain.Serviceability{Served: true, Zone: "ZONE_B", Technology: "FTTH"}, ""},
		"no entry, lenient is default":  {gis.NewStandIn(footprint, gaz, false), side, def, ""},
		"no entry, strict is unserved":  {gis.NewStandIn(footprint, gaz, true), side, unserved, ""},
		"unserved city":                 {gis.NewStandIn(footprint, gaz, false), nowhere, unserved, ""},
		"unserved city, strict":         {gis.NewStandIn(footprint, gaz, true), nowhere, unserved, ""},
		"no gazetteer, served":          {gis.NewStandIn(footprint, nil, true), berlin, def, ""},
		"no gazetteer, unserved":        {gis.NewStandIn(footprint, nil, false), nowhere, unserved, ""},
		"gazetteer failure is an error": {gis.NewStandIn(footprint, table{err: errors.New("db down")}, false), berlin, domain.Serviceability{}, "db down"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := tc.g.Coverage(ctx, tc.a)
			if tc.errMsg != "" {
				assert.EqualError(t, err, tc.errMsg)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestStandInStreetRanges(t *testing.T) {
	a := domain.Address{Street: "Main St", City: "Berlin"}
	got, err := gis.NewStandIn(footprint, gaz, false).StreetRanges(ctx, a)
	require.NoError(t, err)
	assert.Equal(t, gaz.ranges["Main St"], got)

	none, err := gis.NewStandIn(footprint, nil, false).StreetRanges(ctx, a)
	require.NoError(t, err)
	assert.Empty(t, none)

	_, err = gis.NewStandIn(footprint, table{err: errors.New("db down")}, false).StreetRanges(ctx, a)
	assert.EqualError(t, err, "db down")
}
