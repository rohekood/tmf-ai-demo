package repository

import (
	"context"
	"errors"

	"tmf/pkg/audituser"

	"gorm.io/gorm"
)

type txContextKey struct{}

var transactionContextKey txContextKey

// WithTx returns ctx carrying tx: every repository call made with it joins that transaction.
func WithTx(ctx context.Context, tx *gorm.DB) context.Context {
	return context.WithValue(ctx, transactionContextKey, tx)
}

// DBFromContext returns the transaction ctx carries, if any.
func DBFromContext(ctx context.Context) (*gorm.DB, bool) {
	if tx, ok := ctx.Value(transactionContextKey).(*gorm.DB); ok {
		return tx, true
	}
	return nil, false
}

// GetTx returns the transaction the use case opened (TransactionManager.Run) when ctx carries
// one, else defaultDB bound to ctx. Repositories call it for every statement.
func GetTx(ctx context.Context, defaultDB *gorm.DB) *gorm.DB {
	if tx, ok := DBFromContext(ctx); ok {
		return tx
	}
	return defaultDB.WithContext(ctx)
}

// ErrNoTransaction is returned by WriteTx when the context carries no transaction.
var ErrNoTransaction = errors.New("repository: write outside TransactionManager.Run: no transaction in context")

// WriteTx returns the context's transaction for a write to an audited table, and
// ErrNoTransaction when there is none. Every table of this service has the audit trigger, and
// only TransactionManager.Run/RunAs sets app.current_user on the transaction (GAP-016); a write
// on the bare connection would be audited as the database login, silently. Repository writes and
// the outbox worker therefore take their handle from WriteTx, never from GetTx, which is for
// reads. TestRepositoryAndWorkerNeverWriteOnTheBareConnection fails when a write does not.
func WriteTx(ctx context.Context) (*gorm.DB, error) {
	if tx, ok := DBFromContext(ctx); ok && tx != nil {
		return tx, nil
	}
	return nil, ErrNoTransaction
}

// SystemUser is the audit identity of POCV's own workers (outbox relay, timeout monitor) and of
// a message that carries no user (provider replies).
var SystemUser = audituser.SystemUser("pocv")

// SetAuditUser makes the audit trigger attribute every row change of tx to user. The setting is
// transaction-local (set_config(..., true)): it only reaches writes made on tx, so it must run
// on the transaction that does the writing. TransactionManager is the only caller.
func SetAuditUser(tx *gorm.DB, user string) error {
	return tx.Exec("SELECT set_config('app.current_user', ?, true)", user).Error
}

// GormTransactionManager implements ports.TransactionManager on GORM. It is the single place
// that opens a transaction and sets the audit user.
type GormTransactionManager struct {
	db *gorm.DB
}

func NewTransactionManager(db *gorm.DB) *GormTransactionManager {
	return &GormTransactionManager{db: db}
}

// Run executes fn in one transaction acting for the user on ctx (the system user when ctx has
// none); see RunAs.
func (tm *GormTransactionManager) Run(ctx context.Context, fn func(ctx context.Context) error) error {
	return tm.RunAs(ctx, audituser.FromContext(ctx, SystemUser), fn)
}

// RunAs executes fn in one transaction whose first statement sets the audit user, and hands fn
// a context carrying it. fn's error rolls everything back, otherwise the transaction commits.
// Workers pass the system user explicitly so they never act as the user of an event they relay.
//
// When ctx already carries a transaction fn joins it: the outer transaction keeps its audit user
// and there is no savepoint, so a failing fn aborts the whole unit of work rather than leaving a
// half-reverted transaction whose audit setting is gone.
func (tm *GormTransactionManager) RunAs(ctx context.Context, user string, fn func(ctx context.Context) error) error {
	if _, ok := DBFromContext(ctx); ok {
		return fn(ctx)
	}
	return tm.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := SetAuditUser(tx, user); err != nil {
			return err
		}
		return fn(WithTx(ctx, tx))
	})
}
