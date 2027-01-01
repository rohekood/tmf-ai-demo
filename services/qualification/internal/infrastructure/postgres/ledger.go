package postgres

import (
	"context"
	"fmt"

	"tmf/pkg/erasure"
)

// Option configures the repositories and the transaction manager.
type Option func(*options)

type options struct {
	keys *erasure.Keys
}

// WithErasureKeys makes every write that could recreate a customer's data check the tombstone
// ledger first (docs/architecture/PERSONAL_DATA.md s.4.5): a session of an erased customer is
// dropped, and a write made by an erased customer as the acting user is audited as the system.
// Without it no ledger is read (the erasure consumer is off).
func WithErasureKeys(keys *erasure.Keys) Option { return func(o *options) { o.keys = keys } }

func apply(opts []Option) options {
	var o options
	for _, f := range opts {
		f(&o)
	}
	return o
}

// lockCustomer serialises, for the transaction, everything that writes data of one customer against
// that customer's erase: the erase takes the same lock before it writes the ledger, so a write
// either commits first (and the erase removes it) or sees the ledger and writes nothing.
func lockCustomer(ctx context.Context, tx DBTX, ref string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, ref); err != nil {
		return fmt.Errorf("lock customer: %w", err)
	}
	return nil
}

// erased reports whether the customer was erased (the tombstone ledger), holding the customer's
// lock until the end of the transaction. Without keys, or for a blank id, there is nothing to check.
func erased(ctx context.Context, keys *erasure.Keys, tx DBTX, customerID string) (bool, error) {
	if keys == nil || customerID == "" {
		return false, nil
	}
	ref := keys.CustomerRef(erasure.CanonicalCustomerID(customerID))
	if err := lockCustomer(ctx, tx, ref); err != nil {
		return false, err
	}
	var found bool
	if err := tx.QueryRowContext(ctx, erasure.LedgerCheckSQL, ref).Scan(&found); err != nil {
		return false, fmt.Errorf("check erasure ledger: %w", err)
	}
	return found, nil
}
