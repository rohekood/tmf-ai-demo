// Package usecase implements the Geographic Address service on top of the domain rules.
package usecase

import (
	"context"
	"fmt"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// Address validates addresses, registers the valid ones and checks their feasibility against a
// footprint.
type Address struct {
	footprint domain.Footprint
	register  ports.Register
	legacy    *domain.IDCodec
	gazetteer ports.Gazetteer
	strict    bool
}

// Option configures an Address service.
type Option func(*Address)

// WithGazetteer makes the service take the zone and technology of a served address from g. An
// address g has no entry for keeps the footprint's default zone and technology (the answer
// before there was a gazetteer), or, when strict, is out of the footprint.
func WithGazetteer(g ports.Gazetteer, strict bool) Option {
	return func(s *Address) { s.gazetteer, s.strict = g, strict }
}

var _ ports.AddressService = (*Address)(nil)

// New returns the service over the footprint it qualifies addresses against and the register
// that issues and resolves the address ids. legacy, when not nil, opens the sealed ids the
// service issued before it had a register (see Retrieve); nil refuses them.
func New(footprint domain.Footprint, register ports.Register, legacy *domain.IDCodec, opts ...Option) *Address {
	s := &Address{footprint: footprint, register: register, legacy: legacy}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Validate normalizes a and validates it; a valid address is registered and gets its id.
func (s *Address) Validate(ctx context.Context, a domain.Address) (ports.Validation, error) {
	a = a.Normalize()
	v := ports.Validation{Address: a, Failures: domain.Validate(a)}
	if !v.Valid() {
		return v, nil
	}
	id, err := s.register.Register(ctx, a)
	if err != nil {
		return ports.Validation{}, fmt.Errorf("register address: %w", err)
	}
	v.ID = id
	return v, nil
}

// Retrieve returns the registered address the id names, or domain.ErrUnknownAddress.
//
// An id that is not a register id may be a sealed id from before the register (a legacy id).
// When the legacy codec is configured and opens it, the address it carries is registered (it is
// valid and was sealed by this service's secret, so nobody can mint one) and returned with its
// register id, which is the one to keep from now on: the same legacy id keeps resolving, to the
// same register id, because registering an address is idempotent.
func (s *Address) Retrieve(ctx context.Context, id string) (ports.Registered, error) {
	if domain.IsAddressID(id) {
		a, err := s.register.Find(ctx, id)
		if err != nil {
			return ports.Registered{}, err
		}
		return ports.Registered{ID: id, Address: a}, nil
	}
	if s.legacy == nil {
		return ports.Registered{}, domain.ErrUnknownAddress
	}
	a, err := s.legacy.Decode(id)
	if err != nil {
		return ports.Registered{}, err
	}
	rid, err := s.register.Register(ctx, a)
	if err != nil {
		return ports.Registered{}, fmt.Errorf("register legacy address: %w", err)
	}
	return ports.Registered{ID: rid, Address: a}, nil
}

// CheckFeasibility normalizes a and decides whether the service can be delivered there: the
// footprint decides valid and served, then the gazetteer, when there is one, gives the zone and
// technology of the street. The error is a failed gazetteer lookup (it says nothing of the
// address).
func (s *Address) CheckFeasibility(ctx context.Context, a domain.Address) (domain.Address, domain.Feasibility, error) {
	a = a.Normalize()
	f := s.footprint.Assess(a)
	if !f.Feasible || s.gazetteer == nil {
		return a, f, nil
	}
	c, found, err := s.gazetteer.Lookup(ctx, a)
	if err != nil {
		return a, domain.Feasibility{}, fmt.Errorf("look up gazetteer: %w", err)
	}
	switch {
	case found:
		f.Zone, f.Technology = c.Zone, c.Technology
	case s.strict:
		f = domain.Feasibility{Reason: domain.ReasonOutOfFootprint}
	}
	return a, f, nil
}
