package repository

import (
	"context"
	"testing"

	"tmf/pkg/writeguard"
	"tmf/services/pocv/internal/core/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// GAP-016 follow-up: every table has the audit trigger and only TransactionManager.Run/RunAs sets
// the audit user, so a write made on the bare connection is audited as the database login. Two
// guards pin that writes happen under Run: a runtime one (WriteTx refuses a context without a
// transaction, driven below through every write method) and a source scan (no write is issued on
// a handle from GetTx or on a db field, which would bypass WriteTx).

func TestWriteTx_RefusesABareContextAndReturnsTheContextTransaction(t *testing.T) {
	_, err := WriteTx(context.Background())
	assert.ErrorIs(t, err, ErrNoTransaction)

	db := setupTestDB(t)
	tx := db.Begin()
	defer tx.Rollback()
	got, err := WriteTx(WithTx(context.Background(), tx))
	require.NoError(t, err)
	assert.Same(t, tx, got)

	var nilTx *gorm.DB
	_, err = WriteTx(WithTx(context.Background(), nilTx))
	assert.ErrorIs(t, err, ErrNoTransaction, "a nil transaction in the context is no transaction")
}

// Every repository write, called with a context that has no transaction, fails with
// ErrNoTransaction and leaves no row behind (and so no audit row with the wrong user).
func TestWrites_OutsideRunFailAndWriteNothing(t *testing.T) {
	db := setupTestDB(t)
	repo := NewSagaRepository(db)
	ctx := context.Background()

	saga := auditedSaga()
	require.NoError(t, inRun(db, ctx, func(ctx context.Context) error { return repo.Create(ctx, saga, nil) }))
	// The in-memory database is shared with other tests, so compare with what was there before.
	var sagasBefore, aliasesBefore, outboxBefore int64
	require.NoError(t, db.Model(&SagaTable{}).Count(&sagasBefore).Error)
	require.NoError(t, db.Model(&SagaAliasTable{}).Count(&aliasesBefore).Error)
	require.NoError(t, db.Model(&OutboxTable{}).Count(&outboxBefore).Error)

	event := []domain.OutboxEvent{{ID: "bare-evt", Topic: "t", Payload: []byte(`{}`)}}
	renamed := auditedSaga()
	renamed.ID = saga.ID
	renamed.CartID = "renamed-cart"

	writes := map[string]func() error{
		"create":               func() error { return repo.Create(ctx, auditedSaga(), nil) },
		"create with an event": func() error { return repo.Create(ctx, auditedSaga(), event) },
		"update":               func() error { return repo.Update(ctx, renamed, nil) },
		"update with an event": func() error { return repo.Update(ctx, renamed, event) },
		"create alias":         func() error { return repo.CreateAlias(ctx, "bare-alias", saga.ID) },
	}
	for name, write := range writes {
		assert.ErrorIs(t, write(), ErrNoTransaction, name)
	}

	var n int64
	require.NoError(t, db.Model(&SagaTable{}).Count(&n).Error)
	assert.Equal(t, sagasBefore, n, "no saga may have been stored")
	require.NoError(t, db.Model(&SagaTable{}).Where("cart_id = ?", "renamed-cart").Count(&n).Error)
	assert.Zero(t, n, "no update may have reached the table")
	require.NoError(t, db.Model(&SagaAliasTable{}).Count(&n).Error)
	assert.Equal(t, aliasesBefore, n, "no alias may have been stored")
	require.NoError(t, db.Model(&OutboxTable{}).Count(&n).Error)
	assert.Equal(t, outboxBefore, n, "no outbox event may have been stored")
}

// writeGuardConfig is the scan configuration of this service: its repository and its outbox
// worker take their write handle from WriteTx.
var writeGuardConfig = writeguard.Config{
	WriteMethods: []string{"Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "Exec"},
	BareCalls:    []string{"GetTx", "getDB"},
	BareFields:   []string{"db"},
	// ListStalePendingIDs hands its (read-only) handle to the query builder it shares with the
	// EXPLAIN test.
	FlagBareArguments: true,
	ExemptFuncs:       []string{"ListStalePendingIDs"},
}

func TestRepositoryAndWorkerNeverWriteOnTheBareConnection(t *testing.T) {
	found, err := writeguard.ScanDirs(writeGuardConfig, ".", "../worker")
	require.NoError(t, err)
	assert.Empty(t, found,
		"these files write on a handle from GetTx/getDB or on db directly: use WriteTx so the write only happens under TransactionManager.Run")
}
