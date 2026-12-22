package repository_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/product-catalog-management/internal/adapter/repository"
)

// txCtx returns a context carrying an open transaction (audit user set, as Run does), rolled
// back when the test ends. Repository writes need it: WriteTx refuses a bare context. A failed
// statement aborts the transaction (Postgres), so a test that provokes a database error uses
// inTx for it instead.
func txCtx(t *testing.T, db *gorm.DB) context.Context {
	t.Helper()
	tx := db.Begin()
	require.NoError(t, tx.Error)
	t.Cleanup(func() { _ = tx.Rollback().Error })
	require.NoError(t, repository.SetAuditUser(tx, repository.SystemUser))
	return context.WithValue(context.Background(), repository.TxKey, tx)
}

// inTx runs fn in its own committed transaction through the real TransactionManager.
func inTx(db *gorm.DB, fn func(ctx context.Context) error) error {
	return repository.NewTransactionManager(db).Run(context.Background(), fn)
}
