package repository_test

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/customer-engagement/internal/adapter/repository"
	"tmf/services/customer-engagement/internal/core/domain"
)

// ledgerEnv is a migrated database with a repository over it.
type ledgerEnv struct {
	t    *testing.T
	db   *gorm.DB
	repo *repository.Repo
}

func newLedger(t *testing.T) *ledgerEnv {
	t.Helper()
	db := newDB(t)
	return &ledgerEnv{t: t, db: db, repo: repository.NewRepo(db)}
}

// accrue credits the customer's account for a new order; it returns the order id.
func (e *ledgerEnv) accrue(customer string, points int64, at time.Time, expires *time.Time) string {
	e.t.Helper()
	order := uuid.NewString()
	a := accrual(customer, order, points)
	a.CreatedAt, a.ExpiresAt = at, expires
	require.NoError(e.t, run(e.t, e.db, func(ctx context.Context) error {
		ok, err := e.repo.Accrue(ctx, a, uuid.NewString())
		assert.True(e.t, ok)
		return err
	}))
	return order
}

func (e *ledgerEnv) reverse(order string) (rev domain.Reversal) {
	e.t.Helper()
	require.NoError(e.t, run(e.t, e.db, func(ctx context.Context) (err error) {
		rev, err = e.repo.Reverse(ctx, order, uuid.NewString(), t0.Add(time.Hour))
		return err
	}))
	return rev
}

func (e *ledgerEnv) redeem(customer string, points int64, reference string, at time.Time) (applied bool, err error) {
	e.t.Helper()
	err = run(e.t, e.db, func(ctx context.Context) (err error) {
		applied, err = e.repo.Redeem(ctx, uuid.NewString(), customer, points, reference, at)
		return err
	})
	return applied, err
}

func (e *ledgerEnv) expire(lot string, at time.Time) (taken int64, err error) {
	e.t.Helper()
	err = run(e.t, e.db, func(ctx context.Context) (err error) {
		taken, err = e.repo.Expire(ctx, lot, uuid.NewString(), at)
		return err
	})
	return taken, err
}

func (e *ledgerEnv) balance(customer string) int64 {
	e.t.Helper()
	accounts, err := e.repo.ListAccounts(context.Background(), customer)
	require.NoError(e.t, err)
	require.Len(e.t, accounts, 1)
	return accounts[0].Balance
}

// lot returns the accrual transaction of the order.
func (e *ledgerEnv) lot(order string) repository.TransactionModel {
	e.t.Helper()
	var m repository.TransactionModel
	require.NoError(e.t, e.db.First(&m, "order_id = ? AND type = ?", order, domain.TxAccrual).Error)
	return m
}

// assertConsistent pins the invariants of the ledger: the balance is the sum of the customer's
// transactions, never negative, and the lots still hold exactly the balance when nothing expired
// unswept.
func (e *ledgerEnv) assertConsistent(customer string) {
	e.t.Helper()
	var sum, remaining int64
	require.NoError(e.t, e.db.Raw(`SELECT coalesce(sum(points), 0) FROM loyalty_transactions WHERE customer_id = ?`, customer).Scan(&sum).Error)
	require.NoError(e.t, e.db.Raw(`SELECT coalesce(sum(remaining), 0) FROM loyalty_transactions WHERE customer_id = ?`, customer).Scan(&remaining).Error)
	bal := e.balance(customer)
	assert.Equal(e.t, sum, bal, "the balance is the sum of the ledger")
	assert.Equal(e.t, bal, remaining, "and the lots hold exactly it")
	assert.GreaterOrEqual(e.t, bal, int64(0))
}

func TestAccrue_WritesTheLedgerEntryAndLot(t *testing.T) {
	e := newLedger(t)
	exp := t0.AddDate(1, 0, 0)
	order := e.accrue("c1", 40, t0, &exp)

	got, total, err := e.repo.ListTransactions(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	require.Len(t, got, 1)
	assert.Equal(t, domain.TxAccrual, got[0].Type)
	assert.EqualValues(t, 40, got[0].Points)
	assert.Equal(t, order, got[0].OrderID)
	assert.Empty(t, got[0].Reference)
	assert.Equal(t, exp, *got[0].ExpiresAt)
	assert.Equal(t, t0, got[0].CreatedAt)
	assert.EqualValues(t, 40, e.lot(order).Remaining)

	// A duplicate order adds neither a ledger entry nor points.
	a := accrual("c1", order, 40)
	require.NoError(t, run(t, e.db, func(ctx context.Context) error {
		ok, err := e.repo.Accrue(ctx, a, uuid.NewString())
		assert.False(t, ok)
		return err
	}))
	_, total, err = e.repo.ListTransactions(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	e.assertConsistent("c1")
}

func TestListTransactions_NewestFirstPagedAndPerCustomer(t *testing.T) {
	e := newLedger(t)
	ctx := context.Background()
	first := e.accrue("c1", 10, t0, nil)
	second := e.accrue("c1", 20, t0.Add(time.Minute), nil)
	e.accrue("other", 99, t0.Add(time.Hour), nil)
	// Same instant as the second: the later insert is the newer entry.
	third := e.accrue("c1", 30, t0.Add(time.Minute), nil)

	got, total, err := e.repo.ListTransactions(ctx, "c1", 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 3, total, "the other customer's ledger is not counted")
	require.Len(t, got, 3)
	assert.Equal(t, []string{third, second, first}, []string{got[0].OrderID, got[1].OrderID, got[2].OrderID})

	page, total, err := e.repo.ListTransactions(ctx, "c1", 1, 1)
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, page, 1)
	assert.Equal(t, second, page[0].OrderID)

	none, total, err := e.repo.ListTransactions(ctx, "nobody", 0, 10)
	require.NoError(t, err)
	assert.Zero(t, total)
	assert.Empty(t, none)

	one, err := e.repo.GetTransaction(ctx, got[0].ID)
	require.NoError(t, err)
	assert.Equal(t, got[0], one)
	_, err = e.repo.GetTransaction(ctx, uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestMigration_BackfillsExistingAccrualsIntoTheLedger(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 3))
	db := openDB(t, url)
	order, accrualID := uuid.NewString(), uuid.NewString()
	require.NoError(t, db.Exec(`INSERT INTO loyalty_accounts (id, customer_id, balance) VALUES (?, 'c1', 25)`, uuid.NewString()).Error)
	require.NoError(t, db.Exec(`INSERT INTO loyalty_accruals (id, customer_id, order_id, points, basis, created_at) VALUES (?, 'c1', ?, 25, 25, ?)`,
		accrualID, order, t0).Error)

	require.NoError(t, repository.Migrate(url))

	e := &ledgerEnv{t: t, db: db, repo: repository.NewRepo(db)}
	got, total, err := e.repo.ListTransactions(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	assert.Equal(t, domain.Transaction{ID: accrualID, CustomerID: "c1", Type: domain.TxAccrual, Points: 25, OrderID: order, CreatedAt: t0}, got[0])
	e.assertConsistent("c1")
	assert.EqualValues(t, 25, e.reverse(order).Points, "an order accrued before the ledger can be reversed")
	assert.Zero(t, e.balance("c1"))
}

func TestReverse_TakesBackTheUnspentPointsOnceAndNeverGoesNegative(t *testing.T) {
	e := newLedger(t)
	ctx := context.Background()
	orderA := e.accrue("c1", 100, t0, nil)
	orderB := e.accrue("c1", 50, t0.Add(time.Minute), nil)
	applied, err := e.redeem("c1", 30, "ref-1", t0.Add(time.Second))
	require.NoError(t, err)
	require.True(t, applied)

	rev := e.reverse(orderA)
	assert.Equal(t, domain.Reversal{Found: true, Applied: true, Points: 70}, rev, "the 30 already redeemed are not clawed back")
	assert.EqualValues(t, 50, e.balance("c1"))
	assert.Zero(t, e.lot(orderA).Remaining)
	e.assertConsistent("c1")

	again := e.reverse(orderA)
	assert.Equal(t, domain.Reversal{Found: true}, again, "a redelivery changes nothing")
	assert.EqualValues(t, 50, e.balance("c1"))

	assert.Equal(t, domain.Reversal{}, e.reverse(uuid.NewString()), "an order that never accrued has nothing to reverse")

	// Everything of an order spent: the reversal is still recorded, for zero points.
	_, err = e.redeem("c1", 50, "ref-2", t0.Add(time.Hour))
	require.NoError(t, err)
	assert.Equal(t, domain.Reversal{Found: true, Applied: true, Points: 0}, e.reverse(orderB))
	assert.Zero(t, e.balance("c1"))
	e.assertConsistent("c1")

	got, _, err := e.repo.ListTransactions(ctx, "c1", 0, 20)
	require.NoError(t, err)
	var reversals []domain.Transaction
	for _, tx := range got {
		if tx.Type == domain.TxReversal {
			reversals = append(reversals, tx)
		}
	}
	require.Len(t, reversals, 2, "one reversal per order")
	assert.EqualValues(t, 0, reversals[0].Points)
	assert.EqualValues(t, -70, reversals[1].Points)
	assert.Equal(t, orderA, reversals[1].OrderID)
}

func TestReverse_ConcurrentRedeliveriesReverseOnce(t *testing.T) {
	e := newLedger(t)
	order := e.accrue("c1", 100, t0, nil)
	var wg sync.WaitGroup
	var applied atomic.Int64
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			assert.NoError(t, run(t, e.db, func(ctx context.Context) error {
				rev, err := e.repo.Reverse(ctx, order, uuid.NewString(), t0)
				if rev.Applied {
					applied.Add(1)
				}
				return err
			}))
		}()
	}
	wg.Wait()
	assert.EqualValues(t, 1, applied.Load())
	assert.Zero(t, e.balance("c1"))
	e.assertConsistent("c1")
}

func TestRedeem_SpendsSoonestExpiringLotFirstAndIsIdempotentPerReference(t *testing.T) {
	e := newLedger(t)
	soon, later := t0.AddDate(0, 0, 10), t0.AddDate(0, 0, 100)
	forever := e.accrue("c1", 40, t0, nil)
	expiring := e.accrue("c1", 30, t0.Add(time.Minute), &soon)
	lastly := e.accrue("c1", 20, t0.Add(2*time.Minute), &later)

	applied, err := e.redeem("c1", 45, "ref-1", t0.Add(time.Hour))
	require.NoError(t, err)
	assert.True(t, applied)
	assert.Zero(t, e.lot(expiring).Remaining, "the soonest-expiring lot goes first")
	assert.EqualValues(t, 5, e.lot(lastly).Remaining, "then the next to expire")
	assert.EqualValues(t, 40, e.lot(forever).Remaining, "points that never expire are spent last")
	assert.EqualValues(t, 45, e.balance("c1"))
	e.assertConsistent("c1")

	applied, err = e.redeem("c1", 45, "ref-1", t0.Add(2*time.Hour))
	require.NoError(t, err)
	assert.False(t, applied, "the same reference again spends nothing")
	assert.EqualValues(t, 45, e.balance("c1"))

	applied, err = e.redeem("c1", 45, "ref-2", t0.Add(2*time.Hour))
	require.NoError(t, err)
	assert.True(t, applied, "another reference is another redemption")
	assert.Zero(t, e.balance("c1"))
	applied, err = e.redeem("c1", 45, "ref-2", t0.Add(3*time.Hour))
	require.NoError(t, err, "a replay after the balance is spent is still not an error")
	assert.False(t, applied)

	_, err = e.redeem("c2", 1, "ref-1", t0)
	assert.ErrorIs(t, err, domain.ErrInsufficientPoints, "the reference is per customer; c2 has no account")
	e.assertConsistent("c1")
}

func TestRedeem_RefusesMoreThanTheUnexpiredPointsAndChangesNothing(t *testing.T) {
	e := newLedger(t)
	past, future := t0.Add(time.Hour), t0.AddDate(0, 1, 0)
	expired := e.accrue("c1", 50, t0, &past)
	e.accrue("c1", 20, t0, &future)
	now := t0.Add(2 * time.Hour)

	before := e.ledgerSize()
	_, err := e.redeem("c1", 21, "ref-1", now)
	assert.ErrorIs(t, err, domain.ErrInsufficientPoints, "the 50 expired points are not spendable although they are still in the balance")
	_, err = e.redeem("c1", 1000, "ref-big", now)
	assert.ErrorIs(t, err, domain.ErrInsufficientPoints)
	assert.Equal(t, before, e.ledgerSize(), "a refused redemption leaves no ledger entry")
	assert.EqualValues(t, 70, e.balance("c1"))
	assert.EqualValues(t, 50, e.lot(expired).Remaining)

	applied, err := e.redeem("c1", 20, "ref-1", now)
	require.NoError(t, err)
	assert.True(t, applied, "the reference of a refused redemption is free")
	assert.EqualValues(t, 50, e.balance("c1"))
}

func (e *ledgerEnv) ledgerSize() int64 {
	e.t.Helper()
	var n int64
	require.NoError(e.t, e.db.Model(&repository.TransactionModel{}).Count(&n).Error)
	return n
}

// The balance never goes negative under concurrent redemptions: 100 points, eight racers of 30
// each. Whatever the interleaving, exactly three succeed (3 x 30 <= 100 < 4 x 30), the other five
// are refused and the balance is 10.
func TestRedeem_ConcurrentRedemptionsNeverOverdraw(t *testing.T) {
	e := newLedger(t)
	e.accrue("c1", 60, t0, nil)
	e.accrue("c1", 40, t0.Add(time.Minute), nil)
	const racers = 8
	var wg sync.WaitGroup
	var applied, refused atomic.Int64
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ok, err := e.redeem("c1", 30, uuid.NewString(), t0.Add(time.Hour))
			switch {
			case errors.Is(err, domain.ErrInsufficientPoints):
				refused.Add(1)
			case err == nil && ok:
				applied.Add(1)
			default:
				assert.Fail(t, "unexpected outcome", "applied %v, err %v", ok, err)
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.EqualValues(t, 3, applied.Load())
	assert.EqualValues(t, racers-3, refused.Load())
	assert.EqualValues(t, 10, e.balance("c1"))
	e.assertConsistent("c1")
}

// Redemptions racing a reversal and an expiry of the same customer: the outcome depends on the
// order, the invariants do not.
func TestRedeemReverseAndExpire_RacingKeepTheLedgerConsistent(t *testing.T) {
	e := newLedger(t)
	soon := t0.Add(time.Minute)
	reversed := e.accrue("c1", 50, t0, nil)
	expiring := e.accrue("c1", 40, t0, &soon)
	e.accrue("c1", 30, t0, nil)
	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := e.redeem("c1", 25, uuid.NewString(), t0)
			assert.True(t, err == nil || errors.Is(err, domain.ErrInsufficientPoints), "%v", err)
		}()
	}
	wg.Add(2)
	go func() { defer wg.Done(); e.reverse(reversed) }()
	go func() {
		defer wg.Done()
		_, err := e.expire(e.lot(expiring).ID, t0.Add(time.Hour))
		assert.NoError(t, err)
	}()
	wg.Wait()
	e.assertConsistent("c1")
}

func TestExpire_ForfeitsTheUnspentPointsOfADueLotOnce(t *testing.T) {
	e := newLedger(t)
	ctx := context.Background()
	due, never := t0.AddDate(0, 0, 30), t0.AddDate(5, 0, 0)
	spent := e.accrue("c1", 10, t0, &due)
	partly := e.accrue("c1", 60, t0.Add(time.Minute), &due)
	later := e.accrue("c1", 5, t0.Add(2*time.Minute), &never)
	forever := e.accrue("c1", 7, t0.Add(3*time.Minute), nil)
	_, err := e.redeem("c1", 10, "r1", t0)
	require.NoError(t, err)
	_, err = e.redeem("c1", 20, "r2", t0)
	require.NoError(t, err)
	checkAt := due.Add(time.Hour)

	lots, err := e.repo.DueLots(ctx, t0.Add(time.Hour), 10, nil)
	require.NoError(t, err)
	assert.Empty(t, lots, "nothing is due yet")
	lots, err = e.repo.DueLots(ctx, checkAt, 10, nil)
	require.NoError(t, err)
	require.Len(t, lots, 1, "a spent lot, a lot due later and one that never expires are not due")
	assert.Equal(t, partly, lots[0].OrderID)
	e.accrue("c1", 3, t0.Add(4*time.Minute), &due)
	limited, err := e.repo.DueLots(ctx, checkAt, 1, nil)
	require.NoError(t, err)
	require.Len(t, limited, 1, "the limit caps the batch")
	assert.Equal(t, partly, limited[0].OrderID, "oldest expiry, then oldest insert, first")
	skipped, err := e.repo.DueLots(ctx, checkAt, 10, []string{lots[0].ID})
	require.NoError(t, err)
	require.Len(t, skipped, 1, "the skipped lot is left out, the next one comes up")
	assert.NotEqual(t, lots[0].ID, skipped[0].ID)

	taken, err := e.expire(lots[0].ID, t0.Add(time.Hour))
	require.NoError(t, err)
	assert.Zero(t, taken, "not yet due")
	taken, err = e.expire(lots[0].ID, checkAt)
	require.NoError(t, err)
	assert.EqualValues(t, 40, taken)
	assert.EqualValues(t, 15, e.balance("c1"))
	e.assertConsistent("c1")

	taken, err = e.expire(lots[0].ID, checkAt)
	require.NoError(t, err)
	assert.Zero(t, taken, "already expired")
	taken, err = e.expire(e.lot(spent).ID, checkAt)
	require.NoError(t, err)
	assert.Zero(t, taken, "nothing left to expire")
	taken, err = e.expire(e.lot(later).ID, checkAt)
	require.NoError(t, err)
	assert.Zero(t, taken, "not due")
	taken, err = e.expire(e.lot(forever).ID, checkAt.AddDate(50, 0, 0))
	require.NoError(t, err)
	assert.Zero(t, taken, "never expires")
	_, err = e.expire(uuid.NewString(), checkAt)
	assert.ErrorIs(t, err, domain.ErrNotFound)

	// The reversal of an expired order takes back nothing more.
	assert.Equal(t, domain.Reversal{Found: true, Applied: true}, e.reverse(partly))
	e.assertConsistent("c1")

	entries, _, err := e.repo.ListTransactions(ctx, "c1", 0, 50)
	require.NoError(t, err)
	var expiry *domain.Transaction
	for i, tx := range entries {
		if tx.Type == domain.TxExpiry {
			expiry = &entries[i]
		}
	}
	require.NotNil(t, expiry)
	assert.EqualValues(t, -40, expiry.Points)
	assert.Equal(t, partly, expiry.OrderID)
}

func TestLedgerWritesRefuseAContextWithoutATransaction(t *testing.T) {
	e := newLedger(t)
	ctx := context.Background()
	_, err := e.repo.Reverse(ctx, uuid.NewString(), uuid.NewString(), t0)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	_, err = e.repo.Redeem(ctx, uuid.NewString(), "c", 1, "r", t0)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	_, err = e.repo.Expire(ctx, uuid.NewString(), uuid.NewString(), t0)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
}

func TestLotWithoutItsAccountIsAnError(t *testing.T) {
	e := newLedger(t)
	due := t0
	order := e.accrue("c1", 5, t0, &due)
	require.NoError(t, e.db.Exec("DELETE FROM loyalty_accounts WHERE customer_id = 'c1'").Error)
	lot := e.lot(order)

	err := run(t, e.db, func(ctx context.Context) error {
		_, err := e.repo.Reverse(ctx, order, uuid.NewString(), t0)
		return err
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, err = e.expire(lot.ID, t0.Add(time.Hour))
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// nthFailure fails the n-th statement (query, create or update, counted together) that reaches the
// database after it is armed.
type nthFailure struct {
	count, failAt atomic.Int64
	boom          error
}

func injectNth(t *testing.T, db *gorm.DB) *nthFailure {
	t.Helper()
	f := &nthFailure{boom: errors.New("injected failure")}
	fail := func(tx *gorm.DB) {
		if n := f.count.Add(1); f.failAt.Load() == n {
			_ = tx.AddError(f.boom)
		}
	}
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("nth:query", fail))
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("nth:create", fail))
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register("nth:update", fail))
	return f
}

// eachStatementFailing runs scenario once per statement it issues, failing that statement, and
// then once more with none failing: every database error path of the scenario is taken, and each
// must come back as the injected error with nothing committed.
func eachStatementFailing(t *testing.T, db *gorm.DB, scenario func() error) {
	t.Helper()
	f := injectNth(t, db)
	for n := int64(1); ; n++ {
		f.count.Store(0)
		f.failAt.Store(n)
		err := scenario()
		if f.count.Load() < n {
			require.NoError(t, err, "no statement left to fail")
			assert.Greater(t, n, int64(1))
			return
		}
		require.ErrorIs(t, err, f.boom, "statement %d", n)
	}
}

func TestLedgerDatabaseFailuresAreReturned(t *testing.T) {
	ctx := context.Background()
	t.Run("accrue", func(t *testing.T) {
		e := newLedger(t)
		eachStatementFailing(t, e.db, func() error {
			return run(t, e.db, func(ctx context.Context) error {
				_, err := e.repo.Accrue(ctx, accrual("c1", uuid.NewString(), 5), uuid.NewString())
				return err
			})
		})
	})
	t.Run("reverse", func(t *testing.T) {
		e := newLedger(t)
		order := e.accrue("c1", 5, t0, nil)
		eachStatementFailing(t, e.db, func() error {
			return run(t, e.db, func(ctx context.Context) error {
				_, err := e.repo.Reverse(ctx, order, uuid.NewString(), t0)
				return err
			})
		})
	})
	t.Run("redeem", func(t *testing.T) {
		e := newLedger(t)
		e.accrue("c1", 5, t0, nil)
		eachStatementFailing(t, e.db, func() error {
			_, err := e.redeem("c1", 5, uuid.NewString(), t0)
			return err
		})
	})
	t.Run("expire", func(t *testing.T) {
		e := newLedger(t)
		due := t0
		order := e.accrue("c1", 5, t0, &due)
		lot := e.lot(order).ID
		eachStatementFailing(t, e.db, func() error {
			_, err := e.expire(lot, t0.Add(time.Hour))
			return err
		})
	})
	t.Run("reads", func(t *testing.T) {
		e := newLedger(t)
		boom := failOn(e.db, "query", "loyalty_transactions")
		_, _, err := e.repo.ListTransactions(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
		_, err = e.repo.GetTransaction(ctx, uuid.NewString())
		assert.ErrorIs(t, err, boom, "not a 404")
		_, err = e.repo.DueLots(ctx, t0, 10, nil)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("the page query after the count", func(t *testing.T) {
		e := newLedger(t)
		calls := 0
		boom := errors.New("page failed")
		require.NoError(t, e.db.Callback().Query().Before("gorm:query").Register("fail-second", func(tx *gorm.DB) {
			calls++
			if calls == 2 {
				_ = tx.AddError(boom)
			}
		}))
		_, _, err := e.repo.ListTransactions(ctx, "c1", 0, 10)
		assert.ErrorIs(t, err, boom)
	})
}

// A lot the job already forfeited cannot be forfeited again: the second expiry row of the order
// violates loyalty_transactions_order_type_key, and the lot keeps its remaining. This is why the
// runbook of docs/ARCHITECTURE.md section 8.1 refuses to give points back to a forfeited lot.
func TestExpire_AForfeitedLotCannotBeForfeitedTwice(t *testing.T) {
	e := newLedger(t)
	due := t0.AddDate(0, 0, 30)
	order := e.accrue("c1", 10, t0, &due)
	lot := e.lot(order)
	taken, err := e.expire(lot.ID, due.Add(time.Hour))
	require.NoError(t, err)
	assert.EqualValues(t, 10, taken)

	// Points put back on the lot after the forfeit (what the runbook script must not do).
	require.NoError(t, e.db.Exec(`UPDATE loyalty_transactions SET remaining = 3 WHERE id = ?`, lot.ID).Error)
	due2, err := e.repo.DueLots(context.Background(), due.Add(2*time.Hour), 10, nil)
	require.NoError(t, err)
	require.Len(t, due2, 1, "the sweeper picks the lot up again")
	_, err = e.expire(lot.ID, due.Add(2*time.Hour))
	require.ErrorIs(t, err, gorm.ErrDuplicatedKey)
	assert.EqualValues(t, 3, e.lot(order).Remaining, "the points stay on the lot")
}
