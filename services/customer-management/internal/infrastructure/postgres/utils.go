package postgres

import (
	"context"
	"errors"

	"gorm.io/gorm"
)

type txKey struct{}

// ErrNoTransaction is returned by WriteTx when the context carries no transaction.
var ErrNoTransaction = errors.New("postgres: write outside TransactionManager.RunInTransaction: no transaction in context")

// WriteTx returns the context's transaction for a write to an audited table, and
// ErrNoTransaction when there is none. Every table of this service except outbox_events has the
// audit trigger, and only TransactionManager.RunInTransaction sets app.current_user on the
// transaction (GAP-016); a write on the bare connection would be audited as the database login,
// silently. Repository writes therefore take their handle from WriteTx, never from GetTx, which
// is for reads. TestRepositoriesNeverWriteOnTheBareConnection fails when a write does not. The
// outbox event itself is stored through WriteTx too: it is only meaningful in the transaction
// of the change it announces.
func WriteTx(ctx context.Context) (*gorm.DB, error) {
	if tx, ok := ctx.Value(txKey{}).(*gorm.DB); ok && tx != nil {
		return tx, nil
	}
	return nil, ErrNoTransaction
}

// GetTx returns the transaction from the context if present, otherwise returns the db. Reads
// only: a write takes WriteTx.
func GetTx(ctx context.Context, db *gorm.DB) *gorm.DB {
	if tx, ok := ctx.Value(txKey{}).(*gorm.DB); ok {
		return tx
	}
	return db.WithContext(ctx)
}
