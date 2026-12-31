// Package partyid is the one form of a party id the service stores and matches.
package partyid

import (
	"strings"

	"tmf/pkg/erasure"
)

// Canonical returns id trimmed and, for a uuid, lower case and hyphenated (erasure.CanonicalCustomerID,
// the form the tombstone ledger and the erasure confirmation use). A client may supply the id on
// create, so the same person can arrive as ABC..., {abc...} or urn:uuid:abc...; every write and every
// lookup of a party id goes through this function, so an erase by one form of the id finds the rows
// written under another (docs/architecture/PERSONAL_DATA.md 4.13). The database function
// canonical_party_id (migration 000018) computes the same on every write. It lives outside the domain
// package because the kit pulls in the broker client, which the domain must not depend on.
func Canonical(id string) string {
	return erasure.CanonicalCustomerID(strings.TrimSpace(id))
}
