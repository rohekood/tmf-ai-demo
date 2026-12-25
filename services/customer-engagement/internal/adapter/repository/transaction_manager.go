package repository

import (
	"context"
	"errors"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tmf/pkg/audituser"
)

// SystemUser is the audit identity of a write that carries no user.
var SystemUser = audituser.SystemUser("customer-engagement")

// SetAuditUser makes the audit trigger attribute every row change of tx to user. The setting is
// transaction-local (set_config(..., true)): it only reaches writes made on tx.
func SetAuditUser(tx *gorm.DB, user string) error {
	return tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error
}

type txKey struct{}

// TxKey is the context key of the running transaction.
var TxKey = txKey{}

// GormTransactionManager runs functions in a database transaction.
type GormTransactionManager struct{ db *gorm.DB }

// NewTransactionManager returns a manager over db.
func NewTransactionManager(db *gorm.DB) *GormTransactionManager {
	return &GormTransactionManager{db: db}
}

// Run executes fn in a transaction that is committed when fn returns nil and rolled back on an
// error. The acting user of ctx (the system user when absent) is set for the audit trigger
// first. When ctx already carries a transaction fn joins it, so a failure aborts the whole unit
// of work and no second connection is taken.
func (tm *GormTransactionManager) Run(ctx context.Context, fn func(ctx context.Context) error) error {
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		return fn(ctx)
	}
	return tm.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := SetAuditUser(tx, audituser.FromContext(ctx, SystemUser)); err != nil {
			return err
		}
		return fn(context.WithValue(ctx, TxKey, tx))
	})
}

// GetTx returns the context's transaction, else the plain connection. It is for reads: a write
// must use WriteTx.
func GetTx(ctx context.Context, db *gorm.DB) *gorm.DB {
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		return tx
	}
	return db.WithContext(ctx)
}

// ErrNoTransaction is returned by WriteTx when the context carries no transaction.
var ErrNoTransaction = errors.New("repository: write outside TransactionManager.Run: no transaction in context")

// WriteTx returns the context's transaction for a write to an audited table, and
// ErrNoTransaction when there is none: only TransactionManager.Run sets app.current_user, so a
// write on the bare connection would be audited as the database login.
func WriteTx(ctx context.Context) (*gorm.DB, error) {
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		return tx, nil
	}
	return nil, ErrNoTransaction
}

// GormConfig is the GORM configuration of the service. TranslateError turns database errors (a
// unique or foreign key violation) into gorm's typed errors, which the repository maps. GORM's own
// logger is off: it prints every error, including the expected ones (a duplicate name, a missing
// row, a delete refused by a foreign key) that become a 4xx, as unstructured lines that look like
// failures. An unexpected database error is logged once, as JSON, by the HTTP adapter.
func GormConfig() *gorm.Config {
	return &gorm.Config{TranslateError: true, Logger: logger.Discard}
}
