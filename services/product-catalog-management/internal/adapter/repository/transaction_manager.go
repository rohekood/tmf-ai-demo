package repository

import (
	"context"
	"errors"

	"tmf/pkg/audituser"

	"gorm.io/gorm"
)

// SystemUser is the audit identity of the catalog's own workers (outbox relay) and of a
// message that carries no user.
var SystemUser = audituser.SystemUser("product-catalog-management")

// SetAuditUser makes the audit trigger attribute every row change of tx to user. The setting
// is transaction-local (set_config(..., true)): it only reaches writes made on tx, so it must
// run on the transaction that does the writing.
func SetAuditUser(tx *gorm.DB, user string) error {
	return tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error
}

// TransactionKey is the key type for storing transaction in context
type TransactionKey struct{}

// TxKey is the exported key for context - exposed so other packages can potentially inspect it if needed,
// but primarily for internal use by TransactionManager and Repositories.
var TxKey = TransactionKey{}

// TransactionManager interface defines the contract for transaction management
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

type GormTransactionManager struct {
	db *gorm.DB
}

func NewTransactionManager(db *gorm.DB) *GormTransactionManager {
	return &GormTransactionManager{db: db}
}

// Run executes the given function within a transaction.
// The acting user from ctx (the system user when absent) is set for the audit trigger first.
// If the function returns an error, the transaction is rolled back.
// If the function returns nil, the transaction is committed.
//
// When ctx already carries a transaction fn joins it: no second transaction is opened (that
// would take another pooled connection and could not see the outer uncommitted writes), the
// outer transaction keeps its audit user and there is no savepoint, so a failing fn aborts the
// whole unit of work.
func (tm *GormTransactionManager) Run(ctx context.Context, fn func(ctx context.Context) error) error {
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		return fn(ctx)
	}
	return tm.db.Transaction(func(tx *gorm.DB) error {
		if err := SetAuditUser(tx, audituser.FromContext(ctx, SystemUser)); err != nil {
			return err
		}
		// Store the transaction in the context
		txCtx := context.WithValue(ctx, TxKey, tx)
		return fn(txCtx)
	})
}

// GetTx retrieves the transaction from the context if it exists,
// otherwise returns the default db passed as argument.
// This helper is useful for repositories to decide whether to use an existing tx or the base db connection.
func GetTx(ctx context.Context, defaultDB *gorm.DB) *gorm.DB {
	tx, ok := ctx.Value(TxKey).(*gorm.DB)
	if ok && tx != nil {
		return tx
	}
	return defaultDB.WithContext(ctx)
}

// ErrNoTransaction is returned by WriteTx when the context carries no transaction.
var ErrNoTransaction = errors.New("repository: write outside TransactionManager.Run: no transaction in context")

// WriteTx returns the context's transaction for a write to an audited table, and
// ErrNoTransaction when there is none. Every table of this service has the audit trigger, and
// only TransactionManager.Run sets app.current_user on the transaction (GAP-016); a write on the
// bare connection would be audited as the database login, silently. Repository writes and the
// outbox publisher therefore take their handle from WriteTx, never from GetTx, which is for
// reads. TestRepositoryWritesNeverUseTheBareConnection fails when a write does not.
func WriteTx(ctx context.Context) (*gorm.DB, error) {
	if tx, ok := ctx.Value(TxKey).(*gorm.DB); ok && tx != nil {
		return tx, nil
	}
	return nil, ErrNoTransaction
}
