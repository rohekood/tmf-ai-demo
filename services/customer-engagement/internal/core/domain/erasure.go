package domain

import "errors"

// ErrCustomerErased is the answer of a write that would store data of a customer who has been
// erased (docs/architecture/PERSONAL_DATA.md 4.5): the tombstone ledger says so, and the service
// keeps nothing of them. The event handlers drop the event (acknowledge it), a replay answers 404.
var ErrCustomerErased = errors.New("the customer has been erased")

// ErasureResult is what one erase of a customer did, in rows.
type ErasureResult struct {
	// Messages, Accounts, Accruals and Transactions are the rows deleted from communication_messages,
	// loyalty_accounts, loyalty_accruals and loyalty_transactions.
	Messages, Accounts, Accruals, Transactions int64
	// AuditRows is the audit rows redacted.
	AuditRows int64
}

// Found reports whether the erase found data of the customer (redacted audit rows alone are not a
// finding: they exist only because the data did).
func (r ErasureResult) Found() bool {
	return r.Messages+r.Accounts+r.Accruals+r.Transactions > 0
}
