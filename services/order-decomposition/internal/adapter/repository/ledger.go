package repository

import (
	"context"
	"database/sql"
	"fmt"

	"tmf/pkg/erasure"
)

// Option configures the repository.
type Option func(*options)

type options struct {
	keys *erasure.Keys
}

// WithErasureKeys makes every write that could recreate a customer's data check the tombstone
// ledger first (docs/architecture/PERSONAL_DATA.md s.4.5): a decomposition of an erased customer is
// stored anonymised, and a write made by an erased customer as the acting user is audited as the
// system. Without it no ledger is read (the erasure consumer is off).
func WithErasureKeys(keys *erasure.Keys) Option { return func(o *options) { o.keys = keys } }

func apply(opts []Option) options {
	var o options
	for _, f := range opts {
		f(&o)
	}
	return o
}

// dbtx is what the erase statements need from a transaction; gorm's ConnPool inside a gorm
// transaction and a *sql.Tx both satisfy it.
type dbtx interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// lockCustomer serialises, for the transaction, everything that writes data of one customer against
// that customer's erase: the erase takes the same lock before it writes the ledger, so a write
// either commits first (and the erase removes it) or sees the ledger and stores nothing of the
// customer.
func lockCustomer(ctx context.Context, tx dbtx, ref string) error {
	if _, err := tx.ExecContext(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, ref); err != nil {
		return fmt.Errorf("lock customer: %w", err)
	}
	return nil
}

// erased reports whether the customer was erased (the tombstone ledger), holding the customer's
// lock until the end of the transaction. Without keys, or for a blank id, there is nothing to check.
func erased(ctx context.Context, keys *erasure.Keys, tx dbtx, customerID string) (bool, error) {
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
