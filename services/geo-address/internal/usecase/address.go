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
	records   ports.Records
	gazetteer ports.Gazetteer
	strict    bool
	specs     domain.SpecTechnologies
}

// Option configures an Address service.
type Option func(*Address)

// WithGazetteer makes the service take the zone and technology of a served address from g. An
// address g has no entry for keeps the footprint's default zone and technology (the answer
// before there was a gazetteer), or, when strict, is out of the footprint.
func WithGazetteer(g ports.Gazetteer, strict bool) Option {
	return func(s *Address) { s.gazetteer, s.strict = g, strict }
}

// WithSpecTechnologies sets which technologies can deliver which service specification (see
// AssessService). Without it no specification has a requirement.
func WithSpecTechnologies(t domain.SpecTechnologies) Option {
	return func(s *Address) { s.specs = t }
}

var _ ports.AddressService = (*Address)(nil)

// New returns the service over the footprint it qualifies addresses against and the register
// that issues and resolves the address ids, and the store of the validations and checks. legacy, when not nil, opens the sealed ids the
// service issued before it had a register (see Retrieve); nil refuses them.
func New(footprint domain.Footprint, register ports.Register, records ports.Records, legacy *domain.IDCodec, opts ...Option) *Address {
	s := &Address{footprint: footprint, register: register, records: records, legacy: legacy}
	for _, o := range opts {
		o(s)
	}
	return s
}

// Validate normalizes a and validates it. A valid address is registered and gets its id, unless
// it is partial: well-formed but without the house number the gazetteer needs to place it (see
// domain.IncompleteNumber). A partial address is not registered (no id is issued, so asking for
// alternatives never floods the register: the client's pick is validated, and registered, as an
// address of its own); with provideAlternative it lists the candidates. A service without a
// gazetteer has no partial results. The gazetteer is only asked about an address without a house
// number.
func (s *Address) Validate(ctx context.Context, a domain.Address, provideAlternative bool) (ports.Validation, error) {
	a = a.Normalize()
	v := ports.Validation{Address: a, Failures: domain.Validate(a)}
	if len(v.Failures) > 0 {
		return v, nil
	}
	if s.gazetteer != nil {
		if _, numbered := domain.HouseNumber(a.Number); !numbered {
			ranges, err := s.gazetteer.Ranges(ctx, a)
			if err != nil {
				return ports.Validation{}, fmt.Errorf("look up gazetteer: %w", err)
			}
			if domain.IncompleteNumber(a, ranges) {
				v.Missing = []domain.Failure{domain.MissingNumber}
				if provideAlternative {
					v.Alternatives = domain.Alternatives(a, ranges)
				}
				return v, nil
			}
		}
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

// AssessService decides the feasibility of the service specification spec (empty: none) at a: the
// address must be feasible (CheckFeasibility) and its technology one that can deliver the
// specification, else the reason is domain.ReasonTechnologyUnavailable.
func (s *Address) AssessService(ctx context.Context, spec string, a domain.Address) (domain.Address, domain.Feasibility, error) {
	a, f, err := s.CheckFeasibility(ctx, a)
	if err != nil || !f.Feasible || s.specs.Allows(spec, f.Technology) {
		return a, f, err
	}
	return a, domain.Feasibility{Reason: domain.ReasonTechnologyUnavailable}, nil
}

// SaveValidation stores the validation and returns it with its id.
func (s *Address) SaveValidation(ctx context.Context, v domain.Validation) (domain.Validation, error) {
	out, err := s.records.SaveValidation(ctx, v)
	if err != nil {
		return domain.Validation{}, fmt.Errorf("save validation: %w", err)
	}
	return out, nil
}

// GetValidation returns the stored validation, or domain.ErrUnknownResource.
func (s *Address) GetValidation(ctx context.Context, id string) (domain.Validation, error) {
	return s.records.FindValidation(ctx, id)
}

// SaveCheck stores the check and returns it with its id.
func (s *Address) SaveCheck(ctx context.Context, c domain.Check) (domain.Check, error) {
	out, err := s.records.SaveCheck(ctx, c)
	if err != nil {
		return domain.Check{}, fmt.Errorf("save check: %w", err)
	}
	return out, nil
}

// GetCheck returns the stored check, or domain.ErrUnknownResource.
func (s *Address) GetCheck(ctx context.Context, id string) (domain.Check, error) {
	return s.records.FindCheck(ctx, id)
}

// ListChecks returns a page of the stored checks and the total the filter matches.
func (s *Address) ListChecks(ctx context.Context, f domain.CheckFilter) ([]domain.Check, int, error) {
	return s.records.ListChecks(ctx, f)
}
