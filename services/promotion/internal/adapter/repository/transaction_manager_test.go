package repository_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"

	"tmf/pkg/rabbitmq"
	"tmf/pkg/writeguard"
	"tmf/services/promotion/internal/adapter/repository"
	"tmf/services/promotion/internal/core/domain"
)

// auditUsers returns the user_name of every audit row of table for the given action, oldest first.
func auditUsers(t *testing.T, db *gorm.DB, table, action string) []string {
	t.Helper()
	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions
		WHERE table_name = ? AND action = ? ORDER BY action_tstamp_clk`, table, action).Scan(&users).Error)
	return users
}

func TestEveryWriteIsAuditedAsTheActingUser(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	tm := repository.NewTransactionManager(db)
	now := time.Now()

	alice := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, tm.Run(alice, func(ctx context.Context) error {
		return repo.Create(ctx, promo("audited", "Audited", domain.StatusDraft, now))
	}))
	bob := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob")
	require.NoError(t, tm.Run(bob, func(ctx context.Context) error {
		return repo.Update(ctx, promo("audited", "Audited v2", domain.StatusRelease, now))
	}))
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error { return repo.Delete(ctx, "audited") }))

	assert.Equal(t, []string{"alice"}, auditUsers(t, db, "promotions", "I"))
	assert.Equal(t, []string{"alice", "bob"}, auditUsers(t, db, "promotion_patterns", "I"), "the update re-inserts the pattern")
	assert.Equal(t, []string{"alice", "bob"}, auditUsers(t, db, "promotion_actions", "I"), "and its actions")
	assert.Equal(t, []string{"bob"}, auditUsers(t, db, "promotions", "U"))
	assert.Equal(t, []string{"bob"}, auditUsers(t, db, "promotion_actions", "D")[:1], "the update replaced the actions")
	assert.Equal(t, []string{repository.SystemUser}, auditUsers(t, db, "promotions", "D"),
		"no user in the context: the service's system user, never the database login")
	assert.Equal(t, "system.promotion", repository.SystemUser)
}

func TestEveryTableHasTheAuditTriggerExceptTheOutbox(t *testing.T) {
	db := newDB(t)
	var tables []string
	require.NoError(t, db.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name <> 'schema_migrations'`).Scan(&tables).Error)
	// outbox_events is the one table that is not audited, on purpose (migration 000003,
	// POSTGRES_STANDARDS.md s.5 "except outbox_events usually"): it is transient relay bookkeeping.
	require.ElementsMatch(t, []string{"promotions", "promotion_patterns", "promotion_actions", "outbox_events"}, tables)
	for _, table := range tables {
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.triggers
			WHERE event_object_table = ? AND trigger_name = 'audit_trigger'`, table).Scan(&n).Error)
		if table == "outbox_events" {
			assert.Zero(t, n, "the outbox is not audited")
			continue
		}
		assert.Positive(t, n, table+" must be audited")
	}
}

func TestRun_RollsBackWhenTheFunctionFails(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	boom := errors.New("boom")

	err := run(t, db, func(ctx context.Context) error {
		if err := repo.Create(ctx, promo("rolled-back", "Rolled back", domain.StatusDraft, time.Now())); err != nil {
			return err
		}
		return boom
	})

	assert.ErrorIs(t, err, boom)
	_, getErr := repo.Get(context.Background(), "rolled-back")
	assert.ErrorIs(t, getErr, domain.ErrNotFound)
}

func TestRun_ANestedRunJoinsTheOuterTransaction(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	tm := repository.NewTransactionManager(db)
	outer := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "outer")

	err := tm.Run(outer, func(ctx context.Context) error {
		inner := context.WithValue(ctx, rabbitmq.ContextKeyUserID, "inner")
		if err := tm.Run(inner, func(ctx context.Context) error {
			return repo.Create(ctx, promo("joined", "Joined", domain.StatusDraft, time.Now()))
		}); err != nil {
			return err
		}
		// Visible to the outer transaction before it commits, and the failure below undoes it.
		if _, err := repo.Get(ctx, "joined"); err != nil {
			return err
		}
		return errors.New("abort the unit of work")
	})

	require.Error(t, err)
	_, getErr := repo.Get(context.Background(), "joined")
	assert.ErrorIs(t, getErr, domain.ErrNotFound, "the inner write rolled back with the outer transaction")

	require.NoError(t, tm.Run(outer, func(ctx context.Context) error {
		return tm.Run(context.WithValue(ctx, rabbitmq.ContextKeyUserID, "inner"), func(ctx context.Context) error {
			return repo.Create(ctx, promo("joined", "Joined", domain.StatusDraft, time.Now()))
		})
	}))
	assert.Equal(t, []string{"outer"}, auditUsers(t, db, "promotions", "I")[:1], "the outer user stays")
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

// Every audited table has the audit trigger and only TransactionManager.Run sets the audit user, so
// a write on the bare connection would be audited as the database login. Two guards pin that: this
// runtime one (each write method refuses a context without a transaction) and the source scan.
func TestWritesOutsideRunFailAndWriteNothing(t *testing.T) {
	db := newDB(t)
	repo := repository.NewPromotionRepo(db)
	mustCreate(t, db, repo, promo("p", "Original", domain.StatusDraft, time.Now()))
	ctx := context.Background()

	assert.ErrorIs(t, repo.Create(ctx, promo("bare", "Bare", domain.StatusDraft, time.Now())), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.Update(ctx, promo("p", "Renamed behind the back", domain.StatusDraft, time.Now())), repository.ErrNoTransaction)
	assert.ErrorIs(t, repo.Delete(ctx, "p"), repository.ErrNoTransaction)

	var n int64
	require.NoError(t, db.Table("promotions").Where("id = ? OR name = ?", "bare", "Renamed behind the back").Count(&n).Error)
	assert.Zero(t, n)
	got, err := repo.Get(ctx, "p")
	require.NoError(t, err)
	assert.Equal(t, "Original", got.Name)
}

var writeGuardConfig = writeguard.Config{
	WriteMethods:    []string{"Create", "CreateInBatches", "Save", "Update", "Updates", "UpdateColumn", "UpdateColumns", "Delete", "Exec"},
	BareCalls:       []string{"GetTx"},
	BareFields:      []string{"db"},
	FlagBareReturns: true,
	ResultMethods:   []string{"Transaction"},
}

// The one deliberate Exec in the package is SetAuditUser, which runs on the transaction Run
// opened; it is reached through tx, never through a bare handle, so the scan has no exemption.
func TestRepositoryNeverWritesOnTheBareConnection(t *testing.T) {
	found, err := writeguard.ScanDirs(writeGuardConfig, ".")
	require.NoError(t, err)
	assert.Empty(t, found, "these files write on a handle from GetTx or on db directly: use WriteTx")
}

func TestWriteGuardConfig_ReportsABareHandleAndAHelperReturningOne(t *testing.T) {
	const helper = `package p
func w(ctx context.Context) *gorm.DB { return GetTx(ctx, r.db) }
func f(ctx context.Context) { w(ctx).Create(m) }`
	found, err := writeguard.BareWrites("helper.go", helper, writeGuardConfig)
	require.NoError(t, err)
	assert.Len(t, found, 1, "a helper returning a GetTx handle must be reported")

	const bare = `package p
func f(ctx context.Context) { GetTx(ctx, r.db).Create(m) }`
	found, err = writeguard.BareWrites("bare.go", bare, writeGuardConfig)
	require.NoError(t, err)
	assert.Len(t, found, 1, "a write on a GetTx handle must be reported")
}

func TestGormConfig_TranslatesErrorsAndKeepsGormsOwnLoggerQuiet(t *testing.T) {
	cfg := repository.GormConfig()
	assert.True(t, cfg.TranslateError, "the repository maps gorm's typed errors")
	assert.Equal(t, logger.Discard, cfg.Logger, "expected 4xx outcomes must not be logged as errors")
}
