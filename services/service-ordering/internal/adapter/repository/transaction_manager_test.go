package repository_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tmf/pkg/writeguard"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

// run executes fn under TransactionManager.Run, the only way a write reaches the repository.
func run(t *testing.T, db *gorm.DB, fn func(ctx context.Context) error) error {
	t.Helper()
	return repository.NewTransactionManager(db).Run(context.Background(), fn)
}

func TestRun_FailsWhenTheAuditUserCannotBeSet(t *testing.T) {
	db := newDB(t)
	boom := errors.New("no set_config")
	require.NoError(t, db.Callback().Raw().Before("gorm:raw").Register("fail-set-config", func(tx *gorm.DB) {
		_ = tx.AddError(boom)
	}))
	called := false

	err := repository.NewTransactionManager(db).Run(context.Background(), func(context.Context) error {
		called = true
		return nil
	})

	assert.ErrorIs(t, err, boom)
	assert.False(t, called, "no statement may run before the audit user is set")
}

func TestWriteTx_AndGetTx(t *testing.T) {
	db := newDB(t)
	_, err := repository.WriteTx(context.Background())
	assert.ErrorIs(t, err, repository.ErrNoTransaction)

	var nilTx *gorm.DB
	_, err = repository.WriteTx(context.WithValue(context.Background(), repository.TxKey, nilTx))
	assert.ErrorIs(t, err, repository.ErrNoTransaction, "a nil transaction is no transaction")
	assert.NotNil(t, repository.GetTx(context.WithValue(context.Background(), repository.TxKey, nilTx), db))
	assert.NotNil(t, repository.GetTx(context.Background(), db), "reads fall back to the connection")

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		tx, err := repository.WriteTx(ctx)
		require.NoError(t, err)
		assert.Same(t, ctx.Value(repository.TxKey), tx)
		assert.Same(t, tx, repository.GetTx(ctx, db))
		return nil
	}))
}

func TestGormConfig_TranslatesErrorsAndKeepsGormsOwnLoggerQuiet(t *testing.T) {
	cfg := repository.GormConfig()
	assert.True(t, cfg.TranslateError, "the repository maps gorm's typed errors")
	assert.Equal(t, logger.Discard, cfg.Logger, "expected 4xx outcomes must not be logged as errors")
}

var writeGuardConfig = writeguard.Config{
	WriteMethods:    []string{"Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "Exec"},
	BareCalls:       []string{"GetTx"},
	BareFields:      []string{"db"},
	FlagBareReturns: true,
	ResultMethods:   []string{"Transaction"},
}

func TestRepositoryNeverWritesOnTheBareConnection(t *testing.T) {
	found, err := writeguard.ScanDirs(writeGuardConfig, ".")
	require.NoError(t, err)
	assert.Empty(t, found, "these files write on a handle from GetTx or on db directly: use WriteTx")
}

func TestWriteGuardConfig_ReportsABareHandle(t *testing.T) {
	const bare = `package p
func f(ctx context.Context) { GetTx(ctx, r.db).Create(m) }`
	found, err := writeguard.BareWrites("bare.go", bare, writeGuardConfig)
	require.NoError(t, err)
	assert.Len(t, found, 1, "a write on a GetTx handle must be reported")
}

func TestRun_ANestedRunJoinsTheOuterTransaction(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	o := domain.NewOrder(domain.OrderRequest{ExternalID: "nested", Items: []domain.ItemRequest{{ID: "1", SpecificationID: "CFS_HSI"}}}, t0)

	err := tm.Run(context.Background(), func(ctx context.Context) error {
		if err := tm.Run(ctx, func(ctx context.Context) error { _, _, err := repo.CreateOrder(ctx, o); return err }); err != nil {
			return err
		}
		if _, err := repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, false); err != nil {
			return err
		}
		return errors.New("abort the unit of work")
	})

	require.Error(t, err)
	_, getErr := repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
	assert.ErrorIs(t, getErr, domain.ErrNotFound, "the inner write rolled back with the outer transaction")
}
