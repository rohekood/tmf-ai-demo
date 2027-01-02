package domain

import (
	"errors"
	"strings"

	"tmf/pkg/erasure"
)

// ErrCustomerErased is the answer to a manual ticket for a customer who has been erased
// (docs/architecture/PERSONAL_DATA.md 4.5): the ticket would recreate the link the erase removed.
var ErrCustomerErased = errors.New("the customer has been erased")

// CanonicalCustomerID is the one form of a customer id the service stores and matches: trimmed, and
// for a uuid lower case and hyphenated (erasure.CanonicalCustomerID, the form the tombstone ledger
// and the erasure confirmation use), so an erase by one form of an id finds the tickets written
// under another (PERSONAL_DATA.md 4.13).
func CanonicalCustomerID(id string) string {
	return erasure.CanonicalCustomerID(strings.TrimSpace(id))
}

// Anonymise removes what names a person from the ticket: the free text an operator typed and the
// customer link, which becomes tombstone. The ticket stays as an operational record (TMF621: the
// ticket is the work item, its related party is optional). It is the one shape both the erase and
// a late ticket of an erased customer are stored in.
func (t *Ticket) Anonymise(tombstone string) {
	t.Name, t.Description, t.Resolution, t.StatusChangeReason = "", "", "", ""
	t.CustomerID = tombstone
}

// ErasureResult is what one erase of a customer did, in rows.
type ErasureResult struct {
	// Tickets is the trouble tickets whose free text and customer link were removed.
	Tickets int64
	// AuditRows is the audit rows redacted.
	AuditRows int64
	// OutboxRows is the outbox rows scrubbed.
	OutboxRows int64
}

// Found reports whether the erase found anything of the customer.
func (r ErasureResult) Found() bool { return r.Tickets+r.AuditRows+r.OutboxRows > 0 }

// Counts is the per-table row counts of the confirmation (docs/interfaces/customer-erasure.json).
func (r ErasureResult) Counts() map[string]int64 {
	return map[string]int64{
		"trouble_tickets":      r.Tickets,
		"audit.logged_actions": r.AuditRows,
		"outbox_events":        r.OutboxRows,
	}
}
