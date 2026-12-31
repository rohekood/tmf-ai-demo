package domain

import (
	"errors"
	"strings"
)

// ErrCustomerErased is the answer to a request that would act on the agreement of a customer who has
// been erased (docs/architecture/PERSONAL_DATA.md 4.5): nobody can answer it any more.
var ErrCustomerErased = errors.New("the customer of the agreement has been erased")

// ErasedName is the name of an anonymised agreement: the generated name of a live one names the
// order, which links the record to a person (PERSONAL_DATA.md 3.12).
const ErasedName = "Anonymised customer agreement"

// tombstonePrefix starts the replacement customer id of an anonymised record (erasure.NewTombstoneID).
const tombstonePrefix = "erased-"

// IsTombstone reports whether a customer id is the tombstone of an anonymised agreement.
func IsTombstone(customerID string) bool { return strings.HasPrefix(customerID, tombstonePrefix) }

// Anonymised is the agreement as it is kept for the legal period after its customer was erased
// (PERSONAL_DATA.md 4.6, D3): the customer link is the tombstone id, the name and the saga id (which
// leads to the checkout of the person) are stripped; the order, the items, the terms, the validity
// and the signature stay, since they are the contract.
func (a Agreement) Anonymised(tombstone string) Agreement {
	a.CustomerID, a.SagaID, a.Name = tombstone, "", ErasedName
	return a
}

// ErasureResult is what one erase of a customer did, in rows.
type ErasureResult struct {
	// Agreements is the agreements anonymised.
	Agreements int64
	// AuditRows is the audit rows redacted.
	AuditRows int64
}

// Found reports whether the erase found an agreement of the customer.
func (r ErasureResult) Found() bool { return r.Agreements > 0 }
