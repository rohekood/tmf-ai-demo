// Package ports declares what the adapters of the Geographic Address service call.
package ports

import (
	"context"

	"tmf/services/geo-address/internal/core/domain"
)

// Validation is the outcome of validating a submitted address.
type Validation struct {
	// Address is the submitted address, normalized.
	Address domain.Address
	// ID identifies the address in the register when it is valid; empty otherwise.
	ID       string
	Failures []domain.Failure
	// Missing says what a well-formed but incomplete address lacks; it makes the result partial.
	Missing []domain.Failure
	// Alternatives are the candidates for a partial address, only when they were asked for.
	Alternatives []domain.Address
}

// Result is domain.ResultFail, domain.ResultPartial or domain.ResultSuccess.
func (v Validation) Result() string {
	switch {
	case len(v.Failures) > 0:
		return domain.ResultFail
	case len(v.Missing) > 0:
		return domain.ResultPartial
	}
	return domain.ResultSuccess
}

// Registered is an address of the register with its id.
type Registered struct {
	ID      string
	Address domain.Address
}

// Register is the store of the valid addresses the service has seen. It is the only place an
// address id is issued.
type Register interface {
	// Register stores the normalized, valid address unless the register already holds it, and
	// returns its id: a new random one, or the id the address has had since it was first
	// registered, and counts as seeing the address (it revives one that has expired but not yet
	// been pruned). It is safe to call concurrently for the same address: every caller gets the
	// same id and the address is stored once.
	Register(ctx context.Context, a domain.Address) (string, error)
	// Find returns the address the id names, or domain.ErrUnknownAddress (also for anything
	// that is not an id Register can have issued, and for an address that has expired: not
	// validated or read for the retention period). A read counts as seeing the address.
	Find(ctx context.Context, id string) (domain.Address, error)
}

// Pruner deletes what the retention period has expired.
type Pruner interface {
	// Prune deletes the addresses not validated or read for the retention period, with the
	// personal data their audit copies hold, and returns how many it deleted.
	Prune(ctx context.Context) (int64, error)
}

// Eraser removes an address by its id (GDPR erasure by an operator: a register address is not
// keyed by customer, so evt.customer.deleted cannot drive it).
type Eraser interface {
	// Erase deletes the address, the stored validations that name it, the stored checks that
	// hold it, and the personal data of their audit copies, in one transaction. It is idempotent:
	// an unknown, malformed or already erased id deletes nothing and is not an error
	// (domain.Erased.None).
	Erase(ctx context.Context, id string) (domain.Erased, error)
}

// GIS is the geographic information system that knows the network's footprint: the external
// system (docs/interfaces/external/gis.md) the service asks whether an address is served. The
// use cases only see this port; the adapter is chosen by configuration (cmd/server): the
// stand-in (adapter/gis) for tests and staging, a real provider's adapter in production. Both
// take an address that is already valid and normalized.
type GIS interface {
	// Coverage says whether the network serves the address and, if so, in which zone and with
	// which technology; if not, why (domain.ReasonOutOfFootprint, the only reason defined). An address the GIS does not
	// serve is a normal answer, not an error. An error means the GIS could not be asked or
	// answered something that is not an answer; it says nothing of the address.
	Coverage(ctx context.Context, a domain.Address) (domain.Serviceability, error)
	// StreetRanges returns the house-number ranges the GIS holds for the address's city and
	// street (none for an unknown street), in no particular order. They let the service tell
	// that an address without a number is incomplete and propose the candidates.
	StreetRanges(ctx context.Context, a domain.Address) ([]domain.Range, error)
}

// Gazetteer is the street-level coverage of the network: the zone and technology offered at an
// address, which the rule-based footprint does not know.
type Gazetteer interface {
	// Lookup returns the coverage of a normalized address, or false when the gazetteer has no
	// entry for its street and house number. Only the city, street and number take part.
	Lookup(ctx context.Context, a domain.Address) (domain.Coverage, bool, error)
	// Ranges returns the entries of the street of a normalized address in its city (none when the
	// gazetteer does not know the street), in no particular order. Only the city and street take
	// part.
	Ranges(ctx context.Context, a domain.Address) ([]domain.Range, error)
}

// Records is the store of the validations and checks the REST API has answered. Both hold
// addresses (personal data). Ids are issued by the store, random and opaque.
type Records interface {
	// SaveValidation stores v (whatever its ID) under a new id and returns it with that id.
	SaveValidation(ctx context.Context, v domain.Validation) (domain.Validation, error)
	// FindValidation returns the validation, or domain.ErrUnknownResource (also for anything
	// that is not an id SaveValidation can have issued).
	FindValidation(ctx context.Context, id string) (domain.Validation, error)
	// SaveCheck stores c under a new id and returns it with that id.
	SaveCheck(ctx context.Context, c domain.Check) (domain.Check, error)
	// FindCheck returns the check, or domain.ErrUnknownResource.
	FindCheck(ctx context.Context, id string) (domain.Check, error)
	// ListChecks returns the page f selects, newest first, and the number of checks f matches
	// without paging.
	ListChecks(ctx context.Context, f domain.CheckFilter) ([]domain.Check, int, error)
}

// AddressService is the use case surface: TMF673 validation and retrieval, the TMF645
// feasibility check and the stored validations and checks.
type AddressService interface {
	// Validate validates a; provideAlternative asks for the candidates of a partial address.
	Validate(ctx context.Context, a domain.Address, provideAlternative bool) (Validation, error)
	Retrieve(ctx context.Context, id string) (Registered, error)
	CheckFeasibility(ctx context.Context, a domain.Address) (domain.Address, domain.Feasibility, error)
	// AssessService is CheckFeasibility for a service specification (empty: none): the address
	// must also be on a technology that can deliver the specification.
	AssessService(ctx context.Context, spec string, a domain.Address) (domain.Address, domain.Feasibility, error)
	SaveValidation(ctx context.Context, v domain.Validation) (domain.Validation, error)
	GetValidation(ctx context.Context, id string) (domain.Validation, error)
	SaveCheck(ctx context.Context, c domain.Check) (domain.Check, error)
	GetCheck(ctx context.Context, id string) (domain.Check, error)
	ListChecks(ctx context.Context, f domain.CheckFilter) ([]domain.Check, int, error)
}
