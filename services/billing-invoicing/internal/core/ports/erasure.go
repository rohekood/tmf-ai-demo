package ports

import "context"

// CustomerEraser erases the personal data of one customer that the service holds outside its
// legal ledger, in one local transaction (docs/architecture/PERSONAL_DATA.md s.4.3). It is
// idempotent: a second run finds nothing to change and still succeeds.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) error
}
