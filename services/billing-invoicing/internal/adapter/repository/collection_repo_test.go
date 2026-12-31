package repository_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/core/domain"
)

func claim(t *testing.T, db *gorm.DB, at time.Time, lease time.Duration, limit int) []domain.Collection {
	t.Helper()
	var got []domain.Collection
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		var err error
		got, err = repository.NewRepo(db).ClaimCollections(ctx, at, lease, limit)
		return err
	}))
	return got
}

func update(t *testing.T, db *gorm.DB, billID string, from []string, u domain.CollectionUpdate, at time.Time) bool {
	t.Helper()
	var moved bool
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		var err error
		moved, err = repository.NewRepo(db).UpdateCollection(ctx, billID, from, u, at)
		return err
	}))
	return moved
}

func collectionOf(t *testing.T, db *gorm.DB, billID string) domain.Collection {
	t.Helper()
	b, err := repository.NewRepo(db).GetBill(context.Background(), billID)
	require.NoError(t, err)
	require.NotNil(t, b.Collection)
	return *b.Collection
}

func TestEveryNewBillHasOneCollectionOfItsOwn(t *testing.T) {
	db := newDB(t)
	a, b := bill("c1", "2026-12", "EUR", uuid.NewString()), bill("c1", "2026-12", "USD", uuid.NewString())
	require.NoError(t, create(t, db, a, b))

	for _, id := range []string{a.ID, b.ID} {
		c := collectionOf(t, db, id)
		assert.Equal(t, domain.CollectionPending, c.State)
		assert.Equal(t, "c1", c.BillingAccountID)
		assert.Equal(t, t0, c.NextAttemptAt, "due when the bill is issued")
		assert.Zero(t, c.Attempts)
	}
	// The primary key is the bill: a second collection for a bill cannot exist, by construction.
	err := db.Exec(`INSERT INTO bill_collections (bill_id, billing_account_id, state, next_attempt_at) VALUES (?, 'c1', 'pending', now())`, a.ID).Error
	assert.ErrorContains(t, err, "bill_collections_pkey")
	assert.ErrorContains(t, db.Exec(`UPDATE bill_collections SET state = 'weird'`).Error, "check constraint")
	assert.ErrorContains(t, db.Exec(`UPDATE bill_collections SET state = 'charged'`).Error, "bill_collections_charged_chk", "charged needs the payment")
	assert.ErrorContains(t, db.Exec(`UPDATE bill_collections SET state = 'failed'`).Error, "bill_collections_failed_chk", "failed says why")
}

// MIGRATIONS.md s.5 item 6: the migration is applied to a database at version 10 that already holds
// bills, and every one of them gets exactly one collection that is skipped, never charged.
func TestMigration11_BillsThatPredateCollectionAreNeverChargedRetroactively(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 10))
	db := openDB(t, url)
	ids := []string{"00000000-0000-0000-0000-000000000001", "00000000-0000-0000-0000-000000000002", "00000000-0000-0000-0000-000000000003"}
	for i, id := range ids {
		account := []string{"c1", "c1", "c2"}[i]
		require.NoError(t, db.Exec(`INSERT INTO bills (id, billing_account_id, period, period_start, period_end, currency, net_minor, tax_minor, gross_minor, bill_date)
			VALUES (?, ?, ?, now(), now(), 'EUR', 100, 20, 120, now())`, id, account, "2026-1"+strconv.Itoa(i)).Error)
	}
	require.NoError(t, repository.Migrate(url))

	var rows []struct {
		BillID, BillingAccountID, State, FailureReason string
	}
	require.NoError(t, db.Raw(`SELECT bill_id, billing_account_id, state, failure_reason FROM bill_collections ORDER BY bill_id`).Scan(&rows).Error)
	require.Len(t, rows, len(ids), "one collection per existing bill")
	for i, r := range rows {
		assert.Equal(t, ids[i], r.BillID)
		assert.Equal(t, []string{"c1", "c1", "c2"}[i], r.BillingAccountID)
		assert.Equal(t, domain.CollectionSkipped, r.State)
		assert.Equal(t, domain.CollectPredates, r.FailureReason)
	}
	repo := repository.NewRepo(db)
	b, err := repo.GetBill(context.Background(), ids[0])
	require.NoError(t, err)
	require.NotNil(t, b.Collection)
	assert.Equal(t, domain.CollectionSkipped, b.Collection.State)
	assert.Empty(t, claim(t, db, time.Now().Add(time.Hour), time.Minute, 10), "a skipped bill is never claimed")
}

// The down file starts with the LOSSY comment MIGRATIONS.md s.4 requires of a file that drops data.
func TestMigration11_TheDownFileSaysItIsLossy(t *testing.T) {
	raw, err := os.ReadFile("migrations/000011_bill_collections.down.sql")
	require.NoError(t, err)
	first, _, _ := strings.Cut(string(raw), "\n")
	assert.True(t, strings.HasPrefix(first, "-- LOSSY: "), first)
}

func TestClaimTakesOnlyWhatIsDueOldestFirstAndLeasesIt(t *testing.T) {
	db := newDB(t)
	early, late := bill("c1", "2026-11", "EUR", uuid.NewString()), bill("c1", "2026-12", "EUR", uuid.NewString())
	early.BillDate, late.BillDate = t0, t0.Add(time.Hour)
	require.NoError(t, create(t, db, early, late))

	assert.Empty(t, claim(t, db, t0.Add(-time.Minute), time.Minute, 10), "not due yet")
	got := claim(t, db, t0.Add(2*time.Hour), 5*time.Minute, 1)
	require.Len(t, got, 1, "the limit")
	assert.Equal(t, early.ID, got[0].BillID, "oldest first")
	assert.Equal(t, domain.CollectionCollecting, got[0].State)
	assert.Equal(t, 1, got[0].Attempts)

	// The lease keeps it from being claimed again until it runs out.
	rest := claim(t, db, t0.Add(2*time.Hour+time.Minute), 5*time.Minute, 10)
	require.Len(t, rest, 1)
	assert.Equal(t, late.ID, rest[0].BillID)
	taken := claim(t, db, t0.Add(2*time.Hour+6*time.Minute), 5*time.Minute, 10)
	require.Len(t, taken, 2, "both leases ran out: a worker that died loses its claim")
	assert.Equal(t, 2, taken[0].Attempts)
	assert.Equal(t, domain.CollectionCollecting, taken[0].State)
}

func TestClaimedChargedRowStaysChargedAndNeverBecomesCollecting(t *testing.T) {
	db := newDB(t)
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	require.NoError(t, create(t, db, b))
	require.Len(t, claim(t, db, t0, time.Minute, 10), 1)
	require.True(t, update(t, db, b.ID, []string{domain.CollectionCollecting},
		domain.CollectionUpdate{State: domain.CollectionCharged, Amount: 500, Currency: "EUR", PaymentID: uuid.NewString()}, t0))
	got := claim(t, db, t0.Add(2*time.Minute), time.Minute, 10)
	require.Len(t, got, 1)
	assert.Equal(t, domain.CollectionCharged, got[0].State, "allocation is retried, never the charge")
	assert.Equal(t, 500*int64(1), got[0].Amount)
}

func TestUpdateOnlyMovesFromTheNamedStatesAndATerminalStateNeverChanges(t *testing.T) {
	db := newDB(t)
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	require.NoError(t, create(t, db, b))
	collecting := []string{domain.CollectionCollecting}

	assert.False(t, update(t, db, b.ID, collecting, domain.CollectionUpdate{State: domain.CollectionFailed, FailureReason: "x"}, t0), "pending is not collecting")
	require.Len(t, claim(t, db, t0, time.Minute, 10), 1)
	assert.True(t, update(t, db, b.ID, collecting, domain.CollectionUpdate{State: domain.CollectionCollecting, Amount: 3630, Currency: "EUR"}, t0))
	c := collectionOf(t, db, b.ID)
	assert.Equal(t, int64(3630), c.Amount)
	assert.Equal(t, "EUR", c.Currency)

	retry := t0.Add(time.Hour)
	assert.True(t, update(t, db, b.ID, collecting, domain.CollectionUpdate{State: domain.CollectionPending, LastError: "down", NextAttemptAt: retry}, t0))
	c = collectionOf(t, db, b.ID)
	assert.Equal(t, domain.CollectionPending, c.State)
	assert.Equal(t, retry, c.NextAttemptAt)
	assert.Equal(t, "down", c.LastError)
	assert.Empty(t, claim(t, db, t0.Add(time.Minute), time.Minute, 10), "waits out the backoff")
	require.Len(t, claim(t, db, retry, time.Minute, 10), 1)

	assert.True(t, update(t, db, b.ID, collecting, domain.CollectionUpdate{State: domain.CollectionFailed, FailureReason: "InsufficientFunds"}, t0))
	assert.False(t, update(t, db, b.ID, collecting, domain.CollectionUpdate{State: domain.CollectionCharged, PaymentID: uuid.NewString()}, t0), "failed is final")
	c = collectionOf(t, db, b.ID)
	assert.Equal(t, domain.CollectionFailed, c.State)
	assert.Equal(t, "InsufficientFunds", c.FailureReason)
	assert.Empty(t, claim(t, db, t0.Add(24*time.Hour), time.Minute, 10), "a terminal collection is never claimed")
}

func TestUpdateRecordsThePaymentOnACharge(t *testing.T) {
	db := newDB(t)
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	require.NoError(t, create(t, db, b))
	require.Len(t, claim(t, db, t0, time.Minute, 10), 1)
	pay := uuid.NewString()
	require.True(t, update(t, db, b.ID, []string{domain.CollectionCollecting}, domain.CollectionUpdate{State: domain.CollectionCollecting, Amount: 100, Currency: "EUR"}, t0))
	require.True(t, update(t, db, b.ID, []string{domain.CollectionCollecting}, domain.CollectionUpdate{State: domain.CollectionCharged, PaymentID: pay}, t0))
	require.True(t, update(t, db, b.ID, []string{domain.CollectionCharged}, domain.CollectionUpdate{State: domain.CollectionCollected}, t0))
	c := collectionOf(t, db, b.ID)
	assert.Equal(t, domain.CollectionCollected, c.State)
	assert.Equal(t, pay, c.PaymentID)
	assert.Equal(t, int64(100), c.Amount)
}

// Several replicas claiming at once take disjoint rows: every collection is claimed by exactly one.
func TestConcurrentClaimsNeverShareARow(t *testing.T) {
	db := newDB(t)
	const bills = 60
	for i := 0; i < bills; i++ {
		b := bill("c"+uuid.NewString()[:8], "2026-12", "EUR", uuid.NewString())
		require.NoError(t, create(t, db, b))
	}
	var mu sync.Mutex
	seen := map[string]int{}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for r := 0; r < 8; r++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start // all replicas claim at the same moment
			for i := 0; i < 12; i++ {
				var got []domain.Collection
				err := run(t, db, func(ctx context.Context) error {
					var err error
					got, err = repository.NewRepo(db).ClaimCollections(ctx, t0.Add(time.Hour), time.Hour, 20)
					return err
				})
				assert.NoError(t, err)
				mu.Lock()
				for _, c := range got {
					seen[c.BillID]++
				}
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()
	assert.Len(t, seen, bills, "every due collection was claimed")
	for id, n := range seen {
		assert.Equal(t, 1, n, "%s was claimed by more than one replica", id)
	}
}

func TestCollectionWritesRefuseAContextWithoutATransaction(t *testing.T) {
	repo := repository.NewRepo(newDB(t))
	_, err := repo.ClaimCollections(context.Background(), t0, time.Minute, 1)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	_, err = repo.UpdateCollection(context.Background(), uuid.NewString(), nil, domain.CollectionUpdate{}, t0)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

func TestCollectionDatabaseFailuresAreReturned(t *testing.T) {
	t.Run("insert with the bill", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "create", "bill_collections")
		assert.ErrorIs(t, create(t, db, bill("c1", "2026-12", "EUR", uuid.NewString())), boom)
	})
	t.Run("read with the bill", func(t *testing.T) {
		db := newDB(t)
		b := bill("c1", "2026-12", "EUR", uuid.NewString())
		require.NoError(t, create(t, db, b))
		boom := failOn(db, "query", "bill_collections")
		_, err := repository.NewRepo(db).GetBill(context.Background(), b.ID)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("claim", func(t *testing.T) {
		db := newDB(t)
		boom := errors.New("no claim")
		require.NoError(t, db.Callback().Row().Before("gorm:row").Register("fail-claim", func(tx *gorm.DB) {
			if strings.Contains(tx.Statement.SQL.String(), "UPDATE bill_collections") {
				_ = tx.AddError(boom)
			}
		}))
		assert.ErrorIs(t, run(t, db, func(ctx context.Context) error {
			_, err := repository.NewRepo(db).ClaimCollections(ctx, t0, time.Minute, 1)
			return err
		}), boom)
	})
}
