// Package ports declares what the adapters of the Geographic Address service call.
package ports

import "tmf/services/geo-address/internal/core/domain"

// Validation is the outcome of validating a submitted address.
type Validation struct {
	// Address is the submitted address, normalized.
	Address domain.Address
	// ID identifies the address when it is valid; empty otherwise.
	ID       string
	Failures []domain.Failure
}

// Valid reports whether the address passed.
func (v Validation) Valid() bool { return len(v.Failures) == 0 }

// AddressService is the use case surface: TMF673 validation and retrieval, and the TMF645
// feasibility check.
type AddressService interface {
	Validate(a domain.Address) Validation
	Retrieve(id string) (domain.Address, error)
	CheckFeasibility(a domain.Address) (domain.Address, domain.Feasibility)
}
