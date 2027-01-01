// Package usecase implements the Geographic Address service on top of the domain rules.
package usecase

import (
	"context"
	"fmt"
	"log/slog"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// LegacyReadMessage is the log message of every sealed (legacy) address id the service opens. It
// carries no field: the number of these lines over an observation window says whether any client
// still uses a sealed id.
const LegacyReadMessage = "legacy sealed address id opened"

// Address validates addresses, registers the valid ones and checks their feasibility with the
// GIS.
type Address struct {
	gis      ports.GIS
	register ports.Register
	legacy   *domain.IDCodec
	records  ports.Records
	specs    domain.SpecTechnologies
}

// Option configures an Address service.
type Option func(*Address)

// WithSpecTechnologies sets which technologies can deliver which service specification (see
// AssessService). Without it no specification has a requirement.
func WithSpecTechnologies(t domain.SpecTechnologies) Option {
	return func(s *Address) { s.specs = t }
}

var _ ports.AddressService = (*Address)(nil)

// New returns the service over the GIS it asks what the network serves, the register that issues
// and resolves the address ids, and the store of the validations and checks. legacy, when not
// nil, opens the sealed ids the service issued before it had a register (see Retrieve); nil
// refuses them.
func New(gis ports.GIS, register ports.Register, records ports.Records, legacy *domain.IDCodec, opts ...Option) *Address {
	s := &Address{gis: gis, register: register, records: records, legacy: legacy}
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
	if _, numbered := domain.HouseNumber(a.Number); !numbered {
		ranges, err := s.gis.StreetRanges(ctx, a)
		if err != nil {
			return ports.Validation{}, fmt.Errorf("look up GIS: %w", err)
		}
		if domain.IncompleteNumber(a, ranges) {
			v.Missing = []domain.Failure{domain.MissingNumber}
			if provideAlternative {
				v.Alternatives = domain.Alternatives(a, ranges)
			}
			return v, nil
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
	// The counter that decides when the codec can go (gap-025-geo-address-legacy-id-retire): one
	// fixed message per sealed id opened, nothing of the id or the address. Count it in the log.
	slog.Info(LegacyReadMessage)
	rid, err := s.register.Register(ctx, a)
	if err != nil {
		return ports.Registered{}, fmt.Errorf("register legacy address: %w", err)
	}
	return ports.Registered{ID: rid, Address: a}, nil
}

// CheckFeasibility normalizes a and decides whether the service can be delivered there: an
// invalid address is never feasible (the GIS is not asked), a valid one is feasible when the GIS
// serves it, with the zone and technology the GIS gives. The error is a failed GIS call (it says
// nothing of the address).
func (s *Address) CheckFeasibility(ctx context.Context, a domain.Address) (domain.Address, domain.Feasibility, error) {
	a = a.Normalize()
	if failures := domain.Validate(a); len(failures) > 0 {
		return a, domain.Feasibility{Reason: domain.ReasonInvalidAddress, Failures: failures}, nil
	}
	c, err := s.gis.Coverage(ctx, a)
	if err != nil {
		return a, domain.Feasibility{}, fmt.Errorf("look up GIS: %w", err)
	}
	if !c.Served {
		// ReasonOutOfFootprint is the only reason the contract defines (and the only one the REST
		// answer's label and qualification know), so a provider's other or missing reason is
		// reported as it, not passed on. The collapse is logged, the reason value only (never the
		// address), so a real provider's reasons that need a contract change can be noticed.
		if c.Reason != domain.ReasonOutOfFootprint {
			slog.Warn("GIS unserved reason is not in the contract, reported as OUT_OF_FOOTPRINT", "reason", c.Reason)
		}
		return a, domain.Feasibility{Reason: domain.ReasonOutOfFootprint}, nil
	}
	return a, domain.Feasibility{Feasible: true, Zone: c.Zone, Technology: c.Technology}, nil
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
