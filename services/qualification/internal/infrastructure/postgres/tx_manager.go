package postgres

import (
	"context"
	"database/sql"
	"fmt"

	"tmf/pkg/audituser"
)

// SystemUser is the audit identity of the qualification service's own workers (outbox relay)
// and of a message that carries no user.
var SystemUser = audituser.SystemUser("qualification")

// DBTX is the subset of *sql.DB and *sql.Tx the repositories use, so the same statement runs
// standalone or inside the transaction the use case opened.
type DBTX interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type txContextKey struct{}

// GetTx returns the transaction the use case opened (TxManager.Run) when ctx carries one, else
// defaultDB. Repositories call it for every statement.
func GetTx(ctx context.Context, defaultDB *sql.DB) DBTX {
	if tx, ok := ctx.Value(txContextKey{}).(*sql.Tx); ok {
		return tx
	}
	return defaultDB
}

// TxManager implements ports.TransactionManager on database/sql. It is the single place that
// opens a transaction and sets the audit user.
type TxManager struct {
	db *sql.DB
}

func NewTxManager(db *sql.DB) *TxManager { return &TxManager{db: db} }

// Run executes fn in one transaction acting for the user on ctx (the system user when ctx has
// none); see RunAs.
func (m *TxManager) Run(ctx context.Context, fn func(ctx context.Context) error) error {
	return m.RunAs(ctx, audituser.FromContext(ctx, SystemUser), fn)
}

// RunAs executes fn in one transaction whose first statement sets app.current_user, so the
// audit trigger attributes every row fn changes, and hands fn a context carrying it. The setting
// is transaction-local (set_config(..., true)): it only reaches writes made on that transaction.
// fn's error rolls the transaction back, otherwise it commits. Workers pass the system user
// explicitly so they never act as the user of an event they relay.
//
// When ctx already carries a transaction fn joins it (no savepoint, no second audit setting).
func (m *TxManager) RunAs(ctx context.Context, user string, fn func(ctx context.Context) error) error {
	if _, ok := ctx.Value(txContextKey{}).(*sql.Tx); ok {
		return fn(ctx)
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `SELECT set_config('app.current_user', $1, true)`, user); err != nil {
		return fmt.Errorf("failed to set audit user: %w", err)
	}
	if err := fn(context.WithValue(ctx, txContextKey{}, tx)); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("failed to commit transaction: %w", err)
	}
	return nil
}
