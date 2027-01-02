package repository_test

import (
	"context"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/core/domain"
)

func cycleAccounts(t *testing.T, repo *repository.Repo, period, after string, limit int) []string {
	t.Helper()
	got, err := repo.CycleAccounts(context.Background(), period, after, limit)
	require.NoError(t, err)
	return got
}

func TestCycleAccounts_AreTheAccountsTheServiceKnowsWithoutACycleRunForThePeriod(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	require.NoError(t, create(t, db, bill("c4", "2026-11", "EUR", uuid.NewString())))
	require.NoError(t, db.Exec(`INSERT INTO order_sagas (order_id, billing_account_id, saga_id) VALUES ('o1', 'c2', 's1'), ('o2', 'c2', 's2'), ('o3', 'c1', 's3')`).Error)
	require.NoError(t, db.Exec(`INSERT INTO terminated_items (billing_account_id, order_id, item_key, terminated_at, termination_order_id) VALUES ('c3', 'o9', 'i1', now(), 't1'), ('c1', 'o3', 'i1', now(), 't2')`).Error)

	assert.Equal(t, []string{"c1", "c2", "c3", "c4"}, cycleAccounts(t, repo, "2026-12", "", 10), "each once, in id order, from all three records")
	assert.Equal(t, []string{"c1", "c2"}, cycleAccounts(t, repo, "2026-12", "", 2), "the limit")
	assert.Equal(t, []string{"c3", "c4"}, cycleAccounts(t, repo, "2026-12", "c2", 2), "the page after an account")
	assert.Empty(t, cycleAccounts(t, repo, "2026-12", "c4", 10))

	require.NoError(t, run(t, db, func(ctx context.Context) error {
		return repo.RecordCycleRun(ctx, "c2", "2026-12", domain.RunCreated, 1, t0)
	}))
	assert.Equal(t, []string{"c1", "c3", "c4"}, cycleAccounts(t, repo, "2026-12", "", 10), "an account with a run for the period is left out")
	assert.Len(t, cycleAccounts(t, repo, "2027-01", "", 10), 4, "a run is for its period only")
}

func TestRecordCycleRun_IsIdempotentAndTheFirstRecordStands(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, run(t, db, func(ctx context.Context) error {
				return repo.RecordCycleRun(ctx, "c1", "2026-12", domain.RunNothingToBill, 0, t0)
			}))
		}()
	}
	wg.Wait()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		return repo.RecordCycleRun(ctx, "c1", "2026-12", domain.RunCreated, 2, t0.Add(1))
	}))

	var rows []repository.CycleRunModel
	require.NoError(t, db.Find(&rows).Error)
	require.Len(t, rows, 1, "replicas recording the same run make one row")
	assert.Equal(t, domain.RunNothingToBill, rows[0].State, "the first record stands")
	assert.True(t, t0.Equal(rows[0].RanAt))
}

func TestBillCycleRuns_TableRefusesAWrongPeriodOrState(t *testing.T) {
	db := newDB(t)
	assert.Error(t, db.Exec(`INSERT INTO bill_cycle_runs (billing_account_id, period, state, ran_at) VALUES ('c1', '2026-13', 'created', now())`).Error)
	assert.Error(t, db.Exec(`INSERT INTO bill_cycle_runs (billing_account_id, period, state, ran_at) VALUES ('c1', '2026-12', 'later', now())`).Error)
	assert.Error(t, db.Exec(`INSERT INTO bill_cycle_runs (billing_account_id, period, state, bills, ran_at) VALUES ('c1', '2026-12', 'created', -1, now())`).Error)
	assert.NoError(t, db.Exec(`INSERT INTO bill_cycle_runs (billing_account_id, period, state, ran_at) VALUES ('c1', '2026-12', 'created', now())`).Error)
}

func TestCycleRepository_FailuresAndContextsWithoutATransaction(t *testing.T) {
	ctx := context.Background()
	db := newDB(t)
	repo := repository.NewRepo(db)
	assert.Error(t, repo.RecordCycleRun(ctx, "c1", "2026-12", domain.RunCreated, 1, t0), "a write needs the transaction of the context")

	gone, cancel := context.WithCancel(ctx)
	cancel()
	_, err := repo.CycleAccounts(gone, "2026-12", "", 10)
	assert.ErrorIs(t, err, context.Canceled, "a database failure is returned")
}

func TestMigration13_AddsOnlyTheCycleTableAndItsDownFileIsLossyAndLocksBriefly(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 12))
	db := openDB(t, url)
	require.NoError(t, create(t, db, bill("c1", "2026-11", "EUR", uuid.NewString())))
	require.NoError(t, repository.Migrate(url))
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM bill_cycle_runs`).Scan(&n).Error)
	assert.Zero(t, n, "existing bills get no record: the next cycle runs them once, harmlessly")
	assert.Equal(t, []string{"c1"}, cycleAccounts(t, repository.NewRepo(db), "2026-12", "", 10))

	for _, f := range []string{"migrations/000013_bill_cycle_runs.up.sql", "migrations/000013_bill_cycle_runs.down.sql"} {
		raw, err := os.ReadFile(f)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(raw), "SET LOCAL lock_timeout = '5s';"), f+": MIGRATIONS.md s.3 and s.5 item 5")
	}
	raw, err := os.ReadFile("migrations/000013_bill_cycle_runs.down.sql")
	require.NoError(t, err)
	assert.Contains(t, string(raw), "-- LOSSY: ")
	require.NoError(t, repository.Steps(url, -1))
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'bill_cycle_runs'`).Scan(&n).Error)
	assert.Zero(t, n)
	var bills int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM bills`).Scan(&bills).Error)
	assert.Equal(t, int64(1), bills, "the bills are untouched")
}
