package domain

import "errors"

// ErrCustomerErased is the answer to a booking for a customer who has been erased
// (docs/architecture/PERSONAL_DATA.md 4.5): the visit would recreate what the erase removed, and
// nobody is left to be visited.
var ErrCustomerErased = errors.New("the customer has been erased")

// ErasureResult is what one erase of a customer did, in rows.
type ErasureResult struct {
	// Cancelled is the live appointments the erase cancelled (their visit can no longer happen).
	Cancelled int64
	// Appointments is the appointments whose customer link and place were removed.
	Appointments int64
	// WorkOrders is the work orders whose order link was removed.
	WorkOrders int64
	// AuditRows is the audit rows redacted.
	AuditRows int64
	// OutboxRows is the outbox rows scrubbed.
	OutboxRows int64
}

// Found reports whether the erase found anything of the customer.
func (r ErasureResult) Found() bool {
	return r.Appointments+r.WorkOrders+r.AuditRows+r.OutboxRows > 0
}

// Counts is the per-table row counts of the confirmation (docs/interfaces/customer-erasure.json).
func (r ErasureResult) Counts() map[string]int64 {
	return map[string]int64{
		"appointments":           r.Appointments,
		"appointments_cancelled": r.Cancelled,
		"work_orders":            r.WorkOrders,
		"audit.logged_actions":   r.AuditRows,
		"outbox_events":          r.OutboxRows,
	}
}
