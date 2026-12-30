package repository_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"

	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/usecase"
)

// The saga that paid for an order is stored once (the first stands) and read back per order.
func TestOrderSagas_AreRecordedOnceAndReadByOrder(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()

	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.RecordOrder(ctx, "c1", "o1", "saga-1") }))
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.RecordOrder(ctx, "c1", "o2", "saga-2") }))
	require.NoError(t, run(t, db, func(ctx context.Context) error { return repo.RecordOrder(ctx, "c1", "o1", "saga-other") }),
		"a redelivery, or another saga for the same order, is not an error")

	got, err := repo.OrderSagas(ctx, []string{"o1", "o2", "o3"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"o1": "saga-1", "o2": "saga-2"}, got, "the first saga stands, an unknown order is absent")
	none, err := repo.OrderSagas(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, none)

	assert.Error(t, repo.RecordOrder(ctx, "c1", "o9", "s"), "a write needs the transaction of the transaction manager")
}

// A bill is stored with the checkout allocations that prepaid it, which are read back per payment.
func TestCreateBills_StoresTheCheckoutAllocations(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	pay1, pay2 := uuid.NewString(), uuid.NewString()
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	b.Allocations = []domain.Allocation{{PaymentID: pay1, BillID: b.ID, Kind: domain.AllocCheckout, OrderID: "o1", Amount: 11998, Rounding: 1, AllocatedAt: t0}}
	require.NoError(t, create(t, db, b))

	got, err := repo.AllocatedPayments(ctx, []string{pay1, pay2})
	require.NoError(t, err)
	assert.Equal(t, b.Allocations, got)
	none, err := repo.AllocatedPayments(ctx, nil)
	require.NoError(t, err)
	assert.Empty(t, none)

	read, err := repo.GetBill(ctx, b.ID)
	require.NoError(t, err)
	want := b.Allocations[0]
	want.Currency = "EUR"
	assert.Equal(t, []domain.Allocation{want}, read.Allocations, "a bill shows the payments allocated to it, in its currency")

	// A payment is allocated to a bill once, and a payment that pays nothing is not an allocation.
	twice := bill("c1", "2027-01", "EUR", uuid.NewString())
	twice.Allocations = []domain.Allocation{
		{PaymentID: pay2, BillID: twice.ID, Kind: domain.AllocCheckout, OrderID: "o1", Amount: 5, AllocatedAt: t0},
		{PaymentID: pay2, BillID: twice.ID, Kind: domain.AllocCheckout, OrderID: "o1", Amount: 5, AllocatedAt: t0},
	}
	assert.Error(t, create(t, db, twice))
	zero := bill("c1", "2027-02", "EUR", uuid.NewString())
	zero.Allocations = []domain.Allocation{{PaymentID: pay2, BillID: zero.ID, Kind: domain.AllocCheckout, Amount: 0, AllocatedAt: t0}}
	assert.Error(t, create(t, db, zero), "an allocation takes something off the bill")
}

// A later payment is applied to its bill whole, adds to what the bill has paid and moves its state;
// reading the same payment again changes nothing.
func TestAllocateToBill_PaysTheBillMovesItsStateAndIsIdempotentPerPayment(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	b.Prepaid, b.Lines[0].Prepaid, b.Paid = 0, 0, 0
	require.NoError(t, create(t, db, b))
	allocate := func(payment string, amount int64) (bool, error) {
		var applied bool
		err := run(t, db, func(ctx context.Context) error {
			var err error
			_, applied, err = repo.AllocateToBill(ctx, domain.Allocation{PaymentID: payment, BillID: b.ID, Kind: domain.AllocBill, Amount: amount, AllocatedAt: t0})
			return err
		})
		return applied, err
	}
	p1, p2 := uuid.NewString(), uuid.NewString()

	applied, err := allocate(p1, 5000)
	require.NoError(t, err)
	assert.True(t, applied)
	got, err := repo.GetBill(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(5000), got.Paid)
	assert.Equal(t, int64(11998-5000), got.AmountDue())
	assert.Equal(t, domain.StatePartiallyPaid, got.State)

	applied, err = allocate(p1, 5000)
	require.NoError(t, err)
	assert.False(t, applied, "the same payment is allocated once")
	got, _ = repo.GetBill(ctx, b.ID)
	assert.Equal(t, int64(5000), got.Paid, "and the bill is not paid twice")

	applied, err = allocate(p2, 6998)
	require.NoError(t, err)
	assert.True(t, applied)
	got, _ = repo.GetBill(ctx, b.ID)
	assert.Zero(t, got.AmountDue())
	assert.Equal(t, domain.StateSettled, got.State)

	assert.Len(t, got.Allocations, 2, "the bill lists both payments")
	allocs, err := repo.AllocatedPayments(ctx, []string{p1, p2})
	require.NoError(t, err)
	assert.ElementsMatch(t, []domain.Allocation{
		{PaymentID: p1, BillID: b.ID, Kind: domain.AllocBill, Amount: 5000, AllocatedAt: t0},
		{PaymentID: p2, BillID: b.ID, Kind: domain.AllocBill, Amount: 6998, AllocatedAt: t0},
	}, allocs)

	_, err = allocate(uuid.NewString(), 5)
	require.NoError(t, err, "a payment above the amount due is allocated whole: the rest is a credit balance")
	got, _ = repo.GetBill(ctx, b.ID)
	assert.Equal(t, int64(-5), got.AmountDue())
}

// A payment that names a bill whose credit balance was carried on goes to the bill that holds the
// credit now (the end of the carry chain): the extra money is part of that bill's amount due, so it
// is carried or refunded with it instead of being stranded on a bill nothing reads.
func TestAllocateToBill_FollowsTheCarriedCreditToTheBillThatHoldsIt(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	// first owes the customer 100 (overpaid), second took it over (and so owes it on), third took
	// that over: first and second are both carried, third is the open end.
	first := bill("c1", "2026-10", "EUR", uuid.NewString())
	first.Paid = 100
	second := bill("c1", "2026-11", "EUR", uuid.NewString())
	second.CarriedCredit, second.CarriedFrom = 100, []string{first.ID}
	third := bill("c1", "2026-12", "EUR", uuid.NewString())
	third.CarriedCredit, third.CarriedFrom = 100, []string{second.ID}
	require.NoError(t, create(t, db, first))
	require.NoError(t, create(t, db, second))
	require.NoError(t, create(t, db, third))
	payment := uuid.NewString()

	var placed domain.Allocation
	var applied bool
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		var err error
		placed, applied, err = repo.AllocateToBill(ctx, domain.Allocation{PaymentID: payment, BillID: first.ID, Kind: domain.AllocBill, Amount: 700, AllocatedAt: t0})
		return err
	}))

	assert.True(t, applied)
	assert.Equal(t, third.ID, placed.BillID, "the allocation is stored on the bill that holds the credit")
	got, err := repo.GetBill(ctx, third.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(700), got.Paid)
	assert.Equal(t, int64(-800), got.AmountDue(), "the money is part of the open bill's credit balance")
	for _, id := range []string{first.ID, second.ID} {
		old, err := repo.GetBill(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, map[string]int64{first.ID: 100, second.ID: 0}[id], old.Paid, "a carried bill takes nothing")
	}
	open, err := repo.OpenCreditBalances(ctx, "c1", time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(t, err)
	assert.Equal(t, []domain.CreditBalance{{BillID: third.ID, Currency: "EUR", Amount: 800}}, open, "the whole credit is reachable")

	// Reading the payment again changes nothing, even if the chain has moved on since.
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, applied, err = repo.AllocateToBill(ctx, domain.Allocation{PaymentID: payment, BillID: first.ID, Kind: domain.AllocBill, Amount: 700, AllocatedAt: t0})
		return err
	}))
	assert.False(t, applied)
	got, _ = repo.GetBill(ctx, third.ID)
	assert.Equal(t, int64(700), got.Paid)

	// A failure reading the next bill of the chain is returned.
	n := 0
	boom := errors.New("injected failure on the second bill read")
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail:second-bill", func(tx *gorm.DB) {
		if tx.Statement.Table == "bills" {
			if n++; n == 2 {
				_ = tx.AddError(boom)
			}
		}
	}))
	err = run(t, db, func(ctx context.Context) error {
		_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: uuid.NewString(), BillID: first.ID, Kind: domain.AllocBill, Amount: 5, AllocatedAt: t0})
		return err
	})
	assert.ErrorIs(t, err, boom)
}

func TestAllocateToBill_Failures(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	require.NoError(t, create(t, db, b))

	err := run(t, db, func(ctx context.Context) error {
		_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: uuid.NewString(), BillID: uuid.NewString(), Kind: domain.AllocBill, Amount: 5, AllocatedAt: t0})
		return err
	})
	assert.Error(t, err, "the bill must exist")
	err = run(t, db, func(ctx context.Context) error {
		_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: uuid.NewString(), BillID: b.ID, Kind: domain.AllocBill, Amount: 0, AllocatedAt: t0})
		return err
	})
	assert.Error(t, err, "a payment of nothing is not allocated")
	_, _, err = repo.AllocateToBill(context.Background(), domain.Allocation{PaymentID: uuid.NewString(), BillID: b.ID, Kind: domain.AllocBill, Amount: 5})
	assert.Error(t, err, "a write needs the transaction of the transaction manager")
}

// What later payments paid counts when a bill owes the customer money: an overpaid bill is a credit
// balance like one whose credit notes outweigh its charges.
func TestOpenCreditBalances_AnOverpaidBillIsACreditBalance(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	b.Prepaid, b.Lines[0].Prepaid = 0, 0
	require.NoError(t, create(t, db, b))
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: uuid.NewString(), BillID: b.ID, Kind: domain.AllocBill, Amount: 11998 + 250, AllocatedAt: t0})
		return err
	}))

	open, err := repo.OpenCreditBalances(ctx, "c1", time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))

	require.NoError(t, err)
	assert.Equal(t, []domain.CreditBalance{{BillID: b.ID, Currency: "EUR", Amount: 250}}, open)
}

func TestPaymentAllocationTables_RefuseWhatTheDomainNeverMakes(t *testing.T) {
	db := newDB(t)
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	require.NoError(t, create(t, db, b))
	assert.Error(t, db.Exec("UPDATE bills SET paid_minor = -1").Error, "a bill has not paid a negative amount")
	insert := func(payment, kind string) error {
		return db.Exec(`INSERT INTO payment_allocations (payment_id, bill_id, billing_account_id, kind, amount_minor, allocated_at) VALUES (?, ?, 'c1', ?, 5, now())`,
			payment, b.ID, kind).Error
	}
	assert.Error(t, insert(uuid.NewString(), "other"), "kind is checkout or bill")
	require.NoError(t, insert(uuid.NewString(), "checkout"))
}

func TestMigration8_DownDropsTheAllocationsAndKeepsTheBills(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	require.NoError(t, create(t, db, bill("c1", "2026-12", "EUR", uuid.NewString())))

	require.NoError(t, repository.Steps(url, -3))

	var bills, tables, cols int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM bills`).Scan(&bills).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name IN ('payment_allocations', 'order_sagas')`).Scan(&tables).Error)
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'bills' AND column_name = 'paid_minor'`).Scan(&cols).Error)
	assert.Equal(t, int64(1), bills)
	assert.Zero(t, tables)
	assert.Zero(t, cols)
	require.NoError(t, repository.Migrate(url), "and up again")
}

func TestPaymentRepositoryFailuresAreReturned(t *testing.T) {
	ctx := context.Background()
	t.Run("read the sagas", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "order_sagas")
		_, err := repository.NewRepo(db).OrderSagas(ctx, []string{"o1"})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("read the allocations", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "query", "payment_allocations")
		_, err := repository.NewRepo(db).AllocatedPayments(ctx, []string{uuid.NewString()})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("read the allocations of a bill", func(t *testing.T) {
		db := newDB(t)
		b := bill("c1", "2026-12", "EUR", uuid.NewString())
		require.NoError(t, create(t, db, b))
		boom := failOn(db, "query", "payment_allocations")
		_, err := repository.NewRepo(db).GetBill(ctx, b.ID)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("store a checkout allocation", func(t *testing.T) {
		db := newDB(t)
		boom := failOn(db, "create", "payment_allocations")
		b := bill("c1", "2026-12", "EUR", uuid.NewString())
		b.Allocations = []domain.Allocation{{PaymentID: uuid.NewString(), BillID: b.ID, Kind: domain.AllocCheckout, Amount: 5, AllocatedAt: t0}}
		assert.ErrorIs(t, create(t, db, b), boom)
	})
	t.Run("update the bill a later payment pays", func(t *testing.T) {
		db := newDB(t)
		b := bill("c1", "2026-12", "EUR", uuid.NewString())
		require.NoError(t, create(t, db, b))
		boom := failOn(db, "update", "bills")
		err := run(t, db, func(ctx context.Context) error {
			_, _, err := repository.NewRepo(db).AllocateToBill(ctx, domain.Allocation{PaymentID: uuid.NewString(), BillID: b.ID, Kind: domain.AllocBill, Amount: 5, AllocatedAt: t0})
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
}

// reversalFixture is a bill that a later payment of 5000 paid.
func reversalFixture(t *testing.T) (*gorm.DB, *repository.Repo, domain.Bill, string) {
	t.Helper()
	db := newDB(t)
	repo := repository.NewRepo(db)
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	b.Prepaid, b.Lines[0].Prepaid = 0, 0
	require.NoError(t, create(t, db, b))
	payment := uuid.NewString()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: payment, BillID: b.ID, Kind: domain.AllocBill, Amount: 5000, AllocatedAt: t0})
		return err
	}))
	return db, repo, b, payment
}

func reverse(t *testing.T, db *gorm.DB, repo *repository.Repo, account, payment, status string, at time.Time) (domain.Allocation, bool, error) {
	t.Helper()
	var a domain.Allocation
	var done bool
	err := run(t, db, func(ctx context.Context) error {
		var err error
		a, done, err = repo.ReverseAllocation(ctx, account, payment, status, at)
		return err
	})
	return a, done, err
}

// A refunded bill payment is taken off its bill: the amount due is back up, the state follows
// (settled -> partiallyPaid), the allocation stays marked reversed, and a second reversal (or a
// re-allocation of the same payment) changes nothing.
func TestReverseAllocation_PutsTheAmountBackOnTheBillOnceAndKeepsTheRecord(t *testing.T) {
	db, repo, b, p1 := reversalFixture(t)
	ctx := context.Background()
	p2 := uuid.NewString()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: p2, BillID: b.ID, Kind: domain.AllocBill, Amount: 6998, AllocatedAt: t0})
		return err
	}))
	got, _ := repo.GetBill(ctx, b.ID)
	require.Equal(t, domain.StateSettled, got.State)
	at := t0.Add(48 * time.Hour)

	a, done, err := reverse(t, db, repo, "c1", p2, domain.PaymentRefunded, at)

	require.NoError(t, err)
	assert.True(t, done)
	assert.Equal(t, b.ID, a.BillID)
	assert.Equal(t, int64(6998), a.Amount)
	assert.Equal(t, domain.PaymentRefunded, a.ReversedStatus)
	assert.Equal(t, at, a.ReversedAt)
	got, _ = repo.GetBill(ctx, b.ID)
	assert.Equal(t, int64(5000), got.Paid)
	assert.Equal(t, int64(6998), got.AmountDue(), "the bill asks for the money again")
	assert.Equal(t, domain.StatePartiallyPaid, got.State)
	require.Len(t, got.Allocations, 1, "the bill lists the payments that pay it, not the reversed one")
	assert.Equal(t, p1, got.Allocations[0].PaymentID)

	_, done, err = reverse(t, db, repo, "c1", p2, domain.PaymentRefunded, at.Add(time.Hour))
	require.NoError(t, err)
	assert.False(t, done, "a payment is reversed once")
	got, _ = repo.GetBill(ctx, b.ID)
	assert.Equal(t, int64(5000), got.Paid, "and the bill is not charged twice")

	rows, err := repo.AllocatedPayments(ctx, []string{p2})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.True(t, rows[0].Reversed(), "the record stays")
	assert.Equal(t, at, rows[0].ReversedAt)
	var applied bool
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		var err error
		_, applied, err = repo.AllocateToBill(ctx, domain.Allocation{PaymentID: p2, BillID: b.ID, Kind: domain.AllocBill, Amount: 6998, AllocatedAt: t0})
		return err
	}))
	assert.False(t, applied, "a reversed payment is never allocated again")

	_, done, err = reverse(t, db, repo, "c1", p1, domain.PaymentVoided, at)
	require.NoError(t, err)
	assert.True(t, done)
	got, _ = repo.GetBill(ctx, b.ID)
	assert.Equal(t, domain.StateNew, got.State, "nothing is paid any more")
	assert.Equal(t, int64(11998), got.AmountDue())
}

func TestReverseAllocation_OfAPaymentThatWasNeverAllocatedOrIsACheckoutOneChangesNothing(t *testing.T) {
	db, repo, b, _ := reversalFixture(t)
	co := bill("c1", "2027-01", "EUR", uuid.NewString())
	co.Allocations = []domain.Allocation{{PaymentID: uuid.NewString(), BillID: co.ID, Kind: domain.AllocCheckout, Amount: 11998, AllocatedAt: t0}}
	require.NoError(t, create(t, db, co))

	_, done, err := reverse(t, db, repo, "c1", uuid.NewString(), domain.PaymentRefunded, t0)
	require.NoError(t, err)
	assert.False(t, done)
	_, done, err = reverse(t, db, repo, "c1", co.Allocations[0].PaymentID, domain.PaymentRefunded, t0)
	require.NoError(t, err)
	assert.False(t, done, "a checkout payment's refund is a whole-order matter, not a bill payment's")
	got, _ := repo.GetBill(context.Background(), b.ID)
	assert.Equal(t, int64(5000), got.Paid)
}

// The credit balance a reversed payment held is taken off the bills that carried it, as far as the
// credit went: first (gross 1000) is paid by 1000, 200 and 100, so it owes the customer 300; second
// (gross 150) takes that over and still owes 150; third (gross 400) takes that over.
func TestReverseAllocation_UnwindsTheCreditBalanceDownTheCarryChain(t *testing.T) {
	db := newDB(t)
	repo := repository.NewRepo(db)
	ctx := context.Background()
	mk := func(period string, gross int64) domain.Bill {
		b := bill("c1", period, "EUR", uuid.NewString())
		b.Gross, b.Net, b.Tax, b.Prepaid = gross, gross, 0, 0
		b.Lines[0].Gross, b.Lines[0].Net, b.Lines[0].Tax, b.Lines[0].Prepaid = gross, gross, 0, 0
		return b
	}
	first, second, third := mk("2026-10", 1000), mk("2026-11", 150), mk("2026-12", 400)
	require.NoError(t, create(t, db, first))
	p1, p2, p3 := uuid.NewString(), uuid.NewString(), uuid.NewString()
	for id, amount := range map[string]int64{p1: 1000, p2: 200, p3: 100} {
		require.NoError(t, run(t, db, func(ctx context.Context) error {
			_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: id, BillID: first.ID, Kind: domain.AllocBill, Amount: amount, AllocatedAt: t0})
			return err
		}))
	}
	second.CarriedCredit, second.CarriedFrom = 300, []string{first.ID}
	third.CarriedCredit, third.CarriedFrom = 150, []string{second.ID}
	require.NoError(t, create(t, db, second, third))
	due := func(b domain.Bill) (int64, int64, string) {
		got, err := repo.GetBill(ctx, b.ID)
		require.NoError(t, err)
		return got.AmountDue(), got.CarriedCredit, got.State
	}

	_, done, err := reverse(t, db, repo, "c1", p3, domain.PaymentRefunded, t0)
	require.NoError(t, err)
	require.True(t, done)
	d, _, _ := due(first)
	assert.Equal(t, int64(-200), d, "first owes 100 less")
	d2, c, _ := due(second)
	assert.Equal(t, [2]int64{-50, 200}, [2]int64{d2, c}, "second carries 100 less")
	d3, c3, st := due(third)
	assert.Equal(t, [2]int64{350, 50}, [2]int64{d3, c3}, "third carries what second still owes")
	assert.Equal(t, domain.StatePartiallyPaid, st)

	_, done, err = reverse(t, db, repo, "c1", p2, domain.PaymentVoided, t0)
	require.NoError(t, err)
	require.True(t, done)
	d, _, st = due(first)
	assert.Equal(t, int64(0), d)
	assert.Equal(t, domain.StateSettled, st)
	d, c, st = due(second)
	assert.Equal(t, [2]int64{150, 0}, [2]int64{d, c}, "second owes nothing to carry any more, it asks 150")
	assert.Equal(t, domain.StateNew, st)
	d, c, st = due(third)
	assert.Equal(t, [2]int64{400, 0}, [2]int64{d, c}, "and the carry stops at the bill whose credit ran out")
	assert.Equal(t, domain.StateNew, st)
}

func TestReverseAllocation_Failures(t *testing.T) {
	ctx := context.Background()
	t.Run("outside a transaction", func(t *testing.T) {
		db, repo, _, p := reversalFixture(t)
		_, _, err := repo.ReverseAllocation(ctx, "c1", p, domain.PaymentVoided, t0)
		assert.Error(t, err)
		_ = db
	})
	for name, tc := range map[string]struct{ kind, table string }{
		"read the allocation": {"query", "payment_allocations"},
		"mark the allocation": {"update", "payment_allocations"},
		"read the bill":       {"query", "bills"},
		"update the bill":     {"update", "bills"},
	} {
		t.Run(name, func(t *testing.T) {
			db, repo, _, p := reversalFixture(t)
			boom := failOn(db, tc.kind, tc.table)
			_, _, err := reverse(t, db, repo, "c1", p, domain.PaymentVoided, t0)
			assert.ErrorIs(t, err, boom)
		})
	}
	t.Run("read the next bill of the chain", func(t *testing.T) {
		db := newDB(t)
		repo := repository.NewRepo(db)
		first := bill("c1", "2026-10", "EUR", uuid.NewString())
		first.Prepaid, first.Lines[0].Prepaid = 0, 0
		require.NoError(t, create(t, db, first))
		p := uuid.NewString()
		require.NoError(t, run(t, db, func(ctx context.Context) error {
			_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: p, BillID: first.ID, Kind: domain.AllocBill, Amount: 12000, AllocatedAt: t0})
			return err
		}))
		second := bill("c1", "2026-11", "EUR", uuid.NewString())
		second.CarriedCredit, second.CarriedFrom = 2, []string{first.ID}
		require.NoError(t, create(t, db, second))
		n := 0
		boom := errors.New("injected failure on the second bill read")
		require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail:second", func(tx *gorm.DB) {
			if tx.Statement.Table == "bills" {
				if n++; n == 2 {
					_ = tx.AddError(boom)
				}
			}
		}))
		_, _, err := reverse(t, db, repo, "c1", p, domain.PaymentVoided, t0)
		assert.ErrorIs(t, err, boom)
	})
}

// The reversal is audited as the acting user, in the same transaction as the change.
func TestReverseAllocation_IsAudited(t *testing.T) {
	db, repo, b, p := reversalFixture(t)
	tm := repository.NewTransactionManager(db)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, tm.Run(ctx, func(ctx context.Context) error {
		_, _, err := repo.ReverseAllocation(ctx, "c1", p, domain.PaymentRefunded, t0)
		return err
	}))

	var users []string
	require.NoError(t, db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name IN ('bills', 'payment_allocations') AND action = 'U' ORDER BY action_tstamp_clk`).Scan(&users).Error)
	require.Len(t, users, 3, "the fixture's payment bill update, then the allocation and the bill")
	assert.Equal(t, []string{"alice", "alice"}, users[1:], "the reversal: the allocation and the bill")
	_ = b
}

func TestMigration10_ChecksTheReversalAndDownDropsTheReversedAllocationsKeepingTheRest(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Migrate(url))
	db := openDB(t, url)
	repo := repository.NewRepo(db)
	b := bill("c1", "2026-12", "EUR", uuid.NewString())
	b.Prepaid, b.Lines[0].Prepaid = 0, 0
	require.NoError(t, create(t, db, b))
	kept, undone := uuid.NewString(), uuid.NewString()
	for id, amount := range map[string]int64{kept: 5000, undone: 700} {
		require.NoError(t, run(t, db, func(ctx context.Context) error {
			_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: id, BillID: b.ID, Kind: domain.AllocBill, Amount: amount, AllocatedAt: t0})
			return err
		}))
	}
	_, _, err := reverse(t, db, repo, "c1", undone, domain.PaymentRefunded, t0)
	require.NoError(t, err)
	assert.Error(t, db.Exec(`UPDATE payment_allocations SET reversed_status = 'x' WHERE payment_id = ?`, undone).Error, "a known status")
	assert.Error(t, db.Exec(`UPDATE payment_allocations SET reversed_at = NULL WHERE payment_id = ?`, undone).Error, "a status needs a time")

	require.NoError(t, repository.Steps(url, -1))

	var ids []string
	require.NoError(t, db.Raw(`SELECT payment_id::text FROM payment_allocations`).Scan(&ids).Error)
	assert.Equal(t, []string{kept}, ids, "a reversed allocation no longer pays the bill, its record goes")
	var paid int64
	require.NoError(t, db.Raw(`SELECT paid_minor FROM bills`).Scan(&paid).Error)
	assert.Equal(t, int64(5000), paid, "and the books still add up")
	require.NoError(t, repository.Migrate(url), "and up again")
}

// The lookup is scoped to the billing account: a payment id that is allocated under another account
// reverses nothing (defence in depth: the ids come from the account's own list), and the owner
// account still reverses it afterwards.
func TestReverseAllocation_OfAnotherAccountsPaymentChangesNothing(t *testing.T) {
	db, repo, b, p := reversalFixture(t)

	_, done, err := reverse(t, db, repo, "c2", p, domain.PaymentRefunded, t0)

	require.NoError(t, err)
	assert.False(t, done, "c2 has no such payment")
	got, _ := repo.GetBill(context.Background(), b.ID)
	assert.Equal(t, int64(5000), got.Paid)
	rows, err := repo.AllocatedPayments(context.Background(), []string{p})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.False(t, rows[0].Reversed(), "the allocation is untouched")

	_, done, err = reverse(t, db, repo, "c1", p, domain.PaymentRefunded, t0)
	require.NoError(t, err)
	assert.True(t, done, "its own account reverses it")
}

type listedPayments []domain.Payment

func (l listedPayments) Payments(context.Context, string) ([]domain.Payment, error) { return l, nil }

// Two AllocatePayments calls that both read the same refunded payment run at once: the account's
// advisory lock makes the second wait and see the reversal done, so exactly one of them reports it,
// the bill's paid amount falls once (a second fall would take it below what the other payment
// paid), and neither deadlocks (the whole thing is bounded by a timeout).
func TestAllocatePayments_TwoConcurrentReversalsOfOnePaymentReverseOnce(t *testing.T) {
	db, repo, b, p1 := reversalFixture(t)
	p2 := uuid.NewString()
	require.NoError(t, run(t, db, func(ctx context.Context) error {
		_, _, err := repo.AllocateToBill(ctx, domain.Allocation{PaymentID: p2, BillID: b.ID, Kind: domain.AllocBill, Amount: 6998, AllocatedAt: t0})
		return err
	}))
	svc := usecase.New(repo, repository.NewTransactionManager(db), nil, listedPayments{
		{ID: p1, Status: domain.PaymentDone, Currency: "EUR", Amount: 5000, BillID: b.ID},
		{ID: p2, Status: domain.PaymentRefunded, Currency: "EUR", Amount: 6998, BillID: b.ID},
	}, nil)

	const calls = 2
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]domain.AllocationResult, calls)
	errs := make([]error, calls)
	for i := 0; i < calls; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			results[i], errs[i] = svc.AllocatePayments(context.Background(), "c1")
		}()
	}
	finished := make(chan struct{})
	go func() { wg.Wait(); close(finished) }()
	close(start)
	select {
	case <-finished:
	case <-time.After(60 * time.Second):
		t.Fatal("concurrent reversals did not finish: deadlock")
	}

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	assert.Equal(t, 1, len(results[0].Reversed)+len(results[1].Reversed), "exactly one call reports the reversal")
	got, err := repo.GetBill(context.Background(), b.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(5000), got.Paid, "the bill's paid amount fell once, by the refunded payment only")
	assert.Equal(t, domain.StatePartiallyPaid, got.State)
	assert.Equal(t, int64(6998), got.AmountDue())
	rows, err := repo.AllocatedPayments(context.Background(), []string{p1, p2})
	require.NoError(t, err)
	reversed := 0
	for _, r := range rows {
		if r.Reversed() {
			reversed++
			assert.Equal(t, p2, r.PaymentID)
		}
	}
	assert.Equal(t, 1, reversed, "one allocation is marked reversed, the other payment keeps its allocation")
}

// The account advisory lock in AllocatePayments is NOT defence in depth for the bill's paid amount:
// two allocations (or an allocation and a reversal) of different payments are already serialised by
// the bill's row lock, and a payment's own allocation by the unique index and the allocation's row
// lock. It is NEEDED against a bill run, which reads the open credit balances (no row lock), then
// carries them onto the new bill: an allocation committing in between would change a balance the run
// has already read. This holds an account lock the way a bill run does, reads the balances, and
// shows a racing AllocatePayments waits until the lock is released and the balance stayed what the
// run read. Without the lock the allocation commits at once and the second read differs.
func TestAllocatePayments_WaitsForTheAccountLockHeldByABillRun(t *testing.T) {
	db, repo, b, _ := reversalFixture(t)
	ctx := context.Background()
	// Over-pay the bill so it holds a credit balance the run would carry on.
	require.NoError(t, db.Exec(`UPDATE bills SET paid_minor = 13000 WHERE id = ?`, b.ID).Error)
	p2 := uuid.NewString()
	svc := usecase.New(repo, repository.NewTransactionManager(db), nil, listedPayments{
		{ID: p2, Status: domain.PaymentDone, Currency: "EUR", Amount: 500, BillID: b.ID},
	}, nil)
	before := t0.AddDate(0, 3, 0)

	locked, release, allocated := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	runDone := make(chan error, 1)
	var first, second []domain.CreditBalance
	go func() {
		runDone <- run(t, db, func(ctx context.Context) error {
			if err := repo.LockAccount(ctx, "c1"); err != nil {
				return err
			}
			var err error
			if first, err = repo.OpenCreditBalances(ctx, "c1", before); err != nil {
				return err
			}
			close(locked)
			<-release
			second, err = repo.OpenCreditBalances(ctx, "c1", before)
			return err
		})
	}()
	<-locked
	go func() { _, err := svc.AllocatePayments(ctx, "c1"); allocated <- err }()
	awaitAdvisoryLockWaiter(t, db, "c1")
	select {
	case err := <-allocated:
		t.Fatalf("AllocatePayments did not wait for the account lock (err=%v)", err)
	default:
	}
	close(release)
	require.NoError(t, <-runDone)
	select {
	case err := <-allocated:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("AllocatePayments did not finish after the lock was released")
	}

	require.Len(t, first, 1)
	assert.Equal(t, int64(1002), first[0].Amount)
	assert.Equal(t, first, second, "the balances the run read did not move under it")
	got, err := repo.GetBill(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(13500), got.Paid, "the allocation landed once the run was done")
}

// awaitAdvisoryLockWaiter blocks until some backend of the current database waits for the advisory
// lock of the billing account (pg_locks, not granted), seen from another connection of the pool, and
// fails the test after 30 seconds. It replaces a fixed sleep: the caller knows the lock is held, so
// the waiter is the allocation. pg_locks is cluster-wide, so the wait is narrowed to this database
// and to the account's key (a bigint split into classid, the high 32 bits, and objid, the low 32,
// with objsubid 1), derived with the expression LockAccount uses.
func awaitAdvisoryLockWaiter(t *testing.T, db *gorm.DB, billingAccountID string) {
	t.Helper()
	query := `WITH k AS (SELECT ` + repository.AccountLockHashSQL + ` AS key)
		SELECT count(*) FROM pg_locks, k
		WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
		AND classid::bigint = (k.key >> 32) & 4294967295 AND objid::bigint = k.key & 4294967295`
	require.Eventually(t, func() bool {
		var n int64
		err := db.Raw(query, repository.AccountLockName(billingAccountID)).Scan(&n).Error
		return err == nil && n > 0
	}, 30*time.Second, 10*time.Millisecond, "no backend ever waited for the account's advisory lock")
}

// Why LockAccount must be the FIRST statement of the AllocatePayments transaction (task
// gap-025-invoicing-allocation-lock-order). Stale amounts are not the hazard: AllocateToBill
// re-reads the bill FOR UPDATE and writes paid_minor from that fresh row, and the payment's unique
// index makes it once-only, so reads taken before the lock cannot double-count. The hazard is lock
// ORDER. A bill run takes the account lock first and the bill row locks after (CreateBills
// marks the carried bill); an allocation that wrote first would hold the bill's row lock while it
// waits for the account lock, the run would wait for that row: a deadlock, one side killed by
// PostgreSQL. This holds the account lock like a bill run, reads the balance, then carries the bill's
// credit onto a new bill exactly as CreateBills does, while AllocatePayments waits. Both must
// succeed, and the payment must follow the credit to the bill that holds it now. With LockAccount
// moved after the allocation write, one of the two fails with a deadlock.
func TestAllocatePayments_TakesTheAccountLockBeforeAnyBillRowLock(t *testing.T) {
	db, repo, b, _ := reversalFixture(t)
	ctx := context.Background()
	require.NoError(t, db.Exec(`UPDATE bills SET paid_minor = 13000 WHERE id = ?`, b.ID).Error)
	next := bill("c1", "2027-01", "EUR", uuid.NewString())
	next.CarriedCredit, next.CarriedFrom = 1002, []string{b.ID}
	p2 := uuid.NewString()
	svc := usecase.New(repo, repository.NewTransactionManager(db), nil, listedPayments{
		{ID: p2, Status: domain.PaymentDone, Currency: "EUR", Amount: 500, BillID: b.ID},
	}, nil)

	locked, release, allocated := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	runDone := make(chan error, 1)
	go func() {
		runDone <- run(t, db, func(ctx context.Context) error {
			if err := repo.LockAccount(ctx, "c1"); err != nil {
				return err
			}
			if _, err := repo.OpenCreditBalances(ctx, "c1", t0.AddDate(0, 3, 0)); err != nil {
				return err
			}
			close(locked)
			<-release
			return repo.CreateBills(ctx, []domain.Bill{next})
		})
	}()
	<-locked
	go func() { _, err := svc.AllocatePayments(ctx, "c1"); allocated <- err }()
	// The allocation has done everything that does not need the lock (with the lock taken late, that
	// includes the bill's row lock) once its backend waits for the advisory lock; releasing the run
	// now makes it reach for the bill's row, and PostgreSQL (deadlock_timeout 1s) notices a cycle.
	awaitAdvisoryLockWaiter(t, db, "c1")
	close(release)

	select {
	case err := <-runDone:
		require.NoError(t, err, "the bill run was not blocked by the allocation's row lock")
	case <-time.After(30 * time.Second):
		t.Fatal("the bill run did not finish")
	}
	select {
	case err := <-allocated:
		require.NoError(t, err)
	case <-time.After(30 * time.Second):
		t.Fatal("AllocatePayments did not finish")
	}

	old, err := repo.GetBill(ctx, b.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(13000), old.Paid, "the carried bill took nothing")
	got, err := repo.GetBill(ctx, next.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(500), got.Paid, "the payment followed the credit to the bill that holds it")
}

// Two AllocatePayments calls for different payments of one bill, at once: the bill's paid amount is
// the sum of both (the row lock of the bill orders the updates, whatever the account lock does).
func TestAllocatePayments_TwoConcurrentAllocationsToOneBillAddUp(t *testing.T) {
	db, repo, b, _ := reversalFixture(t)
	p2, p3 := uuid.NewString(), uuid.NewString()
	mk := func(id string, amount int64) domain.Payment {
		return domain.Payment{ID: id, Status: domain.PaymentDone, Currency: "EUR", Amount: amount, BillID: b.ID}
	}
	tm := repository.NewTransactionManager(db)
	svcs := []*usecase.Service{
		usecase.New(repo, tm, nil, listedPayments{mk(p2, 1000)}, nil),
		usecase.New(repo, tm, nil, listedPayments{mk(p3, 2000)}, nil),
	}
	var wg sync.WaitGroup
	errs := make([]error, len(svcs))
	start := make(chan struct{})
	for i := range svcs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			_, errs[i] = svcs[i].AllocatePayments(context.Background(), "c1")
		}()
	}
	close(start)
	wg.Wait()

	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	got, err := repo.GetBill(context.Background(), b.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(8000), got.Paid, "5000 + 1000 + 2000, no update lost")
}
