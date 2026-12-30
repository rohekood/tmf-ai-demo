package repository_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/core/domain"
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

	require.NoError(t, repository.Steps(url, -2))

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
