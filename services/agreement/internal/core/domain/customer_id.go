package domain

import (
	"strings"

	"tmf/pkg/erasure"
)

// CanonicalCustomerID is the one form of a customer id the service stores and matches: trimmed, and
// for a uuid lower case and hyphenated (erasure.CanonicalCustomerID, the form the tombstone ledger
// and the erasure confirmation use). Every write and every lookup of a customer id goes through it,
// so an erase by one form of an id finds the rows written under another (PERSONAL_DATA.md 4.13).
// The database function canonical_customer_id (migration 000006) computes the same on every write.
func CanonicalCustomerID(id string) string {
	return erasure.CanonicalCustomerID(strings.TrimSpace(id))
}
