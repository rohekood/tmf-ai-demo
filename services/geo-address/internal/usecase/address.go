// Package usecase implements the Geographic Address service on top of the domain rules.
package usecase

import (
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// Address validates addresses and checks their feasibility against a footprint.
type Address struct {
	footprint domain.Footprint
	ids       domain.IDCodec
}

var _ ports.AddressService = (*Address)(nil)

// New returns the service over the footprint it qualifies addresses against; ids seals and
// opens the address ids.
func New(footprint domain.Footprint, ids domain.IDCodec) *Address {
	return &Address{footprint: footprint, ids: ids}
}

// Validate normalizes a and validates it; a valid address gets its id.
func (s *Address) Validate(a domain.Address) ports.Validation {
	a = a.Normalize()
	v := ports.Validation{Address: a, Failures: domain.Validate(a)}
	if v.Valid() {
		v.ID = s.ids.ID(a)
	}
	return v
}

// Retrieve returns the valid address the id names, or domain.ErrUnknownAddress.
func (s *Address) Retrieve(id string) (domain.Address, error) { return s.ids.Decode(id) }

// CheckFeasibility normalizes a and decides whether the service can be delivered there.
func (s *Address) CheckFeasibility(a domain.Address) (domain.Address, domain.Feasibility) {
	a = a.Normalize()
	return a, s.footprint.Assess(a)
}
