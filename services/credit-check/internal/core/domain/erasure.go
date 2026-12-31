package domain

import "errors"

// ErrCustomerErased is the answer to a write that would store data of a customer who has been
// erased (docs/architecture/PERSONAL_DATA.md 4.5): the erase must not be undone by a late write.
var ErrCustomerErased = errors.New("the customer has been erased")

// ErasureResult is what one erase of a customer did, in rows.
type ErasureResult struct {
	// HistoryDeleted is the credit-history rows deleted (no open arrears and no recent default).
	HistoryDeleted int64
	// HistoryRetained is the credit-history rows kept, restricted to debt recovery and fraud checks
	// (open arrears or a recent default, PERSONAL_DATA.md 4.7), including one kept by an earlier run.
	HistoryRetained int64
	// Exemptions is the credit exemptions deleted (revoked and expired ones too).
	Exemptions int64
	// AuditRows is the audit rows redacted.
	AuditRows int64
}

// Retained reports whether a credit-history row is kept: the confirmation outcome is then retained.
func (r ErasureResult) Retained() bool { return r.HistoryRetained > 0 }

// Found reports whether the erase found anything of the customer to delete or keep.
func (r ErasureResult) Found() bool {
	return r.HistoryDeleted > 0 || r.HistoryRetained > 0 || r.Exemptions > 0
}
