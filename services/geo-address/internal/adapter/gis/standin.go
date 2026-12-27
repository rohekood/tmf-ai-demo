// Package gis holds the adapters of the ports.GIS port. The only one is the stand-in: the
// service's own footprint rules and gazetteer table answering as the external GIS would. It is a
// test double for tests and staging; production runs a real provider's adapter
// (docs/interfaces/external/gis.md).
package gis

import (
	"context"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// StandIn answers the GIS port from the footprint (the unserved cities) and, when there is one,
// the gazetteer table.
type StandIn struct {
	footprint domain.Footprint
	gazetteer ports.Gazetteer
	strict    bool
}

var _ ports.GIS = (*StandIn)(nil)

// NewStandIn returns the stand-in over the footprint and the gazetteer (nil: the footprint
// alone, every served address gets the default zone and technology and no street has ranges).
// An address the gazetteer has no entry for keeps the default zone and technology, or, when
// strict, is out of the footprint.
func NewStandIn(footprint domain.Footprint, g ports.Gazetteer, strict bool) *StandIn {
	return &StandIn{footprint: footprint, gazetteer: g, strict: strict}
}

// Coverage is the footprint's verdict on the city, refined by the gazetteer's entry for the
// street and house number.
func (s *StandIn) Coverage(ctx context.Context, a domain.Address) (domain.Serviceability, error) {
	notServed := domain.Serviceability{Reason: domain.ReasonOutOfFootprint}
	if !s.footprint.Serves(a) {
		return notServed, nil
	}
	served := domain.Serviceability{Served: true, Zone: domain.DefaultZone, Technology: domain.DefaultTechnology}
	if s.gazetteer == nil {
		return served, nil
	}
	c, found, err := s.gazetteer.Lookup(ctx, a)
	switch {
	case err != nil:
		return domain.Serviceability{}, err
	case found:
		served.Zone, served.Technology = c.Zone, c.Technology
	case s.strict:
		return notServed, nil
	}
	return served, nil
}

// StreetRanges is the gazetteer's entries of the street; without a gazetteer there are none.
func (s *StandIn) StreetRanges(ctx context.Context, a domain.Address) ([]domain.Range, error) {
	if s.gazetteer == nil {
		return nil, nil
	}
	return s.gazetteer.Ranges(ctx, a)
}
