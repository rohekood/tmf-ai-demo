package postgres_test

import (
	"context"
	"database/sql"
	"testing"

	"tmf/pkg/writeguard"
	"tmf/services/qualification/internal/infrastructure/postgres"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GAP-016 follow-up: every table has the audit trigger and only TxManager.Run/RunAs sets the
// audit user, so a write made on the bare connection is audited as the database login. Two
// guards pin that writes happen under Run: a runtime one (WriteTx refuses a context without a
// transaction, driven below through every write method) and a source scan (no statement is
// issued on a handle from GetTx or on the db field, which would bypass WriteTx).

func TestWriteTx_RefusesABareContextAndReturnsTheContextTransaction(t *testing.T) {
	_, err := postgres.WriteTx(context.Background())
	assert.ErrorIs(t, err, postgres.ErrNoTransaction)

	db, _ := startPG(t)
	require.NoError(t, runTx(db, context.Background(), func(ctx context.Context) error {
		tx, err := postgres.WriteTx(ctx)
		require.NoError(t, err)
		assert.IsType(t, &sql.Tx{}, tx)
		return nil
	}))
}

// Every repository write, called with a context that has no transaction, fails with
// ErrNoTransaction and leaves no row behind (and so no audit row with the wrong user).
func TestWrites_OutsideRunFailAndWriteNothing(t *testing.T) {
	db, _ := startPG(t)
	sessions, outbox := postgres.NewSessionRepository(db), postgres.NewOutboxRepository(db)
	ctx := context.Background()

	inserted, err := sessions.CreateIfAbsent(ctx, newSession())
	assert.ErrorIs(t, err, postgres.ErrNoTransaction, "session insert")
	assert.False(t, inserted)
	assert.ErrorIs(t, outbox.Add(ctx, newEvent("evt.qual.checked")), postgres.ErrNoTransaction, "outbox event")

	assert.Zero(t, count(t, db, `SELECT count(*) FROM qualification_sessions`), "no session may have been stored")
	assert.Zero(t, count(t, db, `SELECT count(*) FROM outbox_events`), "no outbox event may have been stored")
}

// The outbox worker is driven through RunAs for its claim and its status writes, so it cannot
// reach WriteTx without a transaction; its statements are covered by the scan below.
//
// Statements on a bare handle are all refused here, reads included, except in the named read
// methods: a new method that queries through GetTx or the db field must either take WriteTx or be
// added to the list on purpose. The claim is an UPDATE ... RETURNING issued through QueryContext,
// which is why queries count too.
var writeGuardConfig = writeguard.Config{
	WriteMethods:      []string{"Exec", "ExecContext", "Query", "QueryContext", "QueryRow", "QueryRowContext"},
	BareCalls:         []string{"GetTx"},
	BareFields:        []string{"db"},
	FlagBareArguments: true,
	// A helper that returns a handle from GetTx or db would hide a bad write behind its own result
	// (helper(ctx).Create), which the scan cannot follow, so no function may return one.
	FlagBareReturns: true,
	// Get and FindExpired are the two read methods of the session repository.
	ExemptFuncs: []string{"Get", "FindExpired"},
}

func TestRepositoriesAndWorkerNeverWriteOnTheBareConnection(t *testing.T) {
	found, err := writeguard.ScanDirs(writeGuardConfig, ".")
	require.NoError(t, err)
	assert.Empty(t, found,
		"these files issue a statement on a handle from GetTx or on db directly: use WriteTx so the write only happens under TxManager.Run")
}

// The outbox worker's statements (the claim and the status updates) are refused without a
// transaction too, and nothing is claimed.
func TestOutboxWorker_StatementsOutsideRunAreRefused(t *testing.T) {
	db, _ := startPG(t)
	w := postgres.NewOutboxWorker(db, nil, "ex", quietLogger())
	_, err := w.ClaimOn(context.Background())
	assert.ErrorIs(t, err, postgres.ErrNoTransaction)
	_, err = w.ExecOn(context.Background(), `UPDATE outbox_events SET status = 'PUBLISHED'`)
	assert.ErrorIs(t, err, postgres.ErrNoTransaction)
}

// Reads join the transaction of the context (GetTx), so a read inside Run sees what the same Run
// wrote and has not committed yet.
func TestReadsInsideRunSeeTheTransactionsUncommittedWrites(t *testing.T) {
	db, _ := startPG(t)
	repo := postgres.NewSessionRepository(db)
	s := newSession()
	require.NoError(t, runTx(db, context.Background(), func(ctx context.Context) error {
		_, err := repo.CreateIfAbsent(ctx, s)
		require.NoError(t, err)
		got, err := repo.Get(ctx, s.ID)
		require.NoError(t, err)
		assert.Equal(t, s.ID, got.ID)
		return nil
	}))
}

// Pins that this service's scan configuration reports a helper returning a GetTx handle
// (FlagBareReturns): turning the option off would leave the guard silently weaker.
func TestWriteGuardConfig_ReportsABareHandleReturnedFromAHelper(t *testing.T) {
	const helper = `package p
func writer(ctx context.Context) *gorm.DB { return GetTx(ctx, r.db) }
func f(ctx context.Context) { writer(ctx).Create(m) }`
	found, err := writeguard.BareWrites("helper.go", helper, writeGuardConfig)
	require.NoError(t, err)
	assert.Len(t, found, 1, "a helper returning a GetTx handle must be reported")
}
