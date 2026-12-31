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
	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/core/domain"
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
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	a, w := booking(uid("06"), "TECH-001", slot)

	alice := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, tm.Run(alice, func(ctx context.Context) error { return repo.CreateAppointment(ctx, a, w) }))
	bob := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "bob")
	require.NoError(t, tm.Run(bob, func(ctx context.Context) error {
		return repo.SetAppointmentStatus(ctx, a.ID, domain.AppointmentCompleted, time.Now())
	}))
	require.NoError(t, tm.Run(context.Background(), func(ctx context.Context) error {
		w.State = domain.WorkInProgress
		return repo.UpdateWorkOrder(ctx, w)
	}))

	assert.Equal(t, []string{"alice"}, auditUsers(t, db, "appointments", "I"))
	assert.Equal(t, []string{"alice"}, auditUsers(t, db, "work_orders", "I"))
	assert.Equal(t, []string{"bob"}, auditUsers(t, db, "appointments", "U"))
	assert.Equal(t, []string{repository.SystemUser}, auditUsers(t, db, "work_orders", "U"),
		"no user in the context: the service's system user, never the database login")
	assert.Equal(t, "system.appointment", repository.SystemUser)
}

func TestEveryTableHasTheAuditTrigger(t *testing.T) {
	db := newDB(t)
	var tables []string
	require.NoError(t, db.Raw(`SELECT table_name FROM information_schema.tables
		WHERE table_schema = 'public' AND table_type = 'BASE TABLE' AND table_name <> 'schema_migrations'`).Scan(&tables).Error)
	// outbox_events is the one table that is not audited, on purpose (migration 000003,
	// POSTGRES_STANDARDS.md s.5 "except outbox_events usually"): it is transient relay bookkeeping.
	// erased_customers is the tombstone ledger (migration 000007, PERSONAL_DATA.md 4.5): it holds
	// HMAC references only, written by the erase transaction, and an audit copy of it would be
	// one more list of erased customers.
	require.ElementsMatch(t, []string{"technicians", "technician_shifts", "technician_areas", "appointments", "work_orders", "outbox_events", "erased_customers"}, tables)
	for _, table := range tables {
		if table == "outbox_events" || table == "erased_customers" {
			continue
		}
		var n int64
		require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.triggers
			WHERE event_object_table = ? AND trigger_name = 'audit_trigger'`, table).Scan(&n).Error)
		assert.Positive(t, n, table+" must be audited")
	}
}

func TestRun_RollsBackWhenTheFunctionFails(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	boom := errors.New("boom")

	a, w := booking(uid("05"), "TECH-001", slot)
	err := run(t, db, func(ctx context.Context) error {
		if err := repo.CreateAppointment(ctx, a, w); err != nil {
			return err
		}
		return boom
	})

	assert.ErrorIs(t, err, boom)
	_, getErr := repo.GetAppointment(context.Background(), a.ID)
	assert.ErrorIs(t, getErr, domain.ErrNotFound)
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

// Every table has the audit trigger and only TransactionManager.Run sets the audit user, so a
// write on the bare connection would be audited as the database login. Two guards pin that: this
// runtime one (each write method refuses a context without a transaction) and the source scan.
func TestGormConfig_TranslatesErrorsAndKeepsGormsOwnLoggerQuiet(t *testing.T) {
	cfg := repository.GormConfig()
	assert.True(t, cfg.TranslateError, "the repository maps gorm's typed errors")
	assert.Equal(t, logger.Discard, cfg.Logger, "expected 4xx outcomes must not be logged as errors")
}

func TestRun_ANestedRunJoinsTheOuterTransaction(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	tm := repository.NewTransactionManager(db)
	outer := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "outer")
	a, w := booking(uid("07"), "TECH-001", slot)

	err := tm.Run(outer, func(ctx context.Context) error {
		inner := context.WithValue(ctx, rabbitmq.ContextKeyUserID, "inner")
		if err := tm.Run(inner, func(ctx context.Context) error { return repo.CreateAppointment(ctx, a, w) }); err != nil {
			return err
		}
		if _, err := repo.GetAppointment(ctx, a.ID); err != nil {
			return err
		}
		return errors.New("abort the unit of work")
	})

	require.Error(t, err)
	_, getErr := repo.GetAppointment(context.Background(), a.ID)
	assert.ErrorIs(t, getErr, domain.ErrNotFound, "the inner write rolled back with the outer transaction")

	require.NoError(t, tm.Run(outer, func(ctx context.Context) error {
		return tm.Run(context.WithValue(ctx, rabbitmq.ContextKeyUserID, "inner"), func(ctx context.Context) error {
			return repo.CreateAppointment(ctx, a, w)
		})
	}))
	assert.Equal(t, []string{"outer"}, auditUsers(t, db, "appointments", "I")[:1], "the outer user stays")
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
