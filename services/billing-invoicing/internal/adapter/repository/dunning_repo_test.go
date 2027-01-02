package repository_test

import (
	"context"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/billing-invoicing/internal/adapter/repository"
	"tmf/services/billing-invoicing/internal/core/domain"
)

// unpaid is a bill owing 120.00 (nothing paid at checkout), issued at t0.
func unpaid(account string, period string) domain.Bill {
	b := bill(account, period, "EUR", uuid.NewString())
	b.Prepaid, b.Lines[0].Prepaid, b.BillDate = 0, 0, t0
	return b
}

func dun(t *testing.T, db *gorm.DB, fn func(r *repository.Repo, ctx context.Context) error) error {
	t.Helper()
	return run(t, db, func(ctx context.Context) error { return fn(repository.NewRepo(db), ctx) })
}

func newOverdue(t *testing.T, db *gorm.DB, before time.Time, limit int) []domain.DunningCase {
	t.Helper()
	got, err := repository.NewRepo(db).NewOverdue(context.Background(), before, limit)
	require.NoError(t, err)
	return got
}

func openCases(t *testing.T, db *gorm.DB) []domain.DunningCase {
	t.Helper()
	got, err := repository.NewRepo(db).OpenCases(context.Background(), "", 100)
	require.NoError(t, err)
	return got
}

func start(t *testing.T, db *gorm.DB, c domain.DunningCase, at time.Time) bool {
	t.Helper()
	var ok bool
	require.NoError(t, dun(t, db, func(r *repository.Repo, ctx context.Context) (err error) {
		ok, err = r.StartDunning(ctx, c, at)
		return err
	}))
	return ok
}

func TestNewOverdue_FindsUnpaidBillsPastTheCutoffOldestFirstWithoutARecord(t *testing.T) {
	db := newDB(t)
	old, older, paid, young := unpaid("c1", "2026-10"), unpaid("c1", "2026-11"), bill("c1", "2026-09", "EUR", uuid.NewString()), unpaid("c2", "2026-12")
	old.BillDate, older.BillDate, young.BillDate = t0.Add(-48*time.Hour), t0.Add(-72*time.Hour), t0.Add(time.Hour)
	legacy := unpaid("c3", "2026-08")
	legacy.BillDate = t0.Add(-240 * time.Hour)
	require.NoError(t, create(t, db, old, older, paid, young, legacy))
	require.NoError(t, db.Exec(`UPDATE bill_collections SET state = 'skipped', failure_reason = 'predatesCollection' WHERE bill_id = ?`, legacy.ID).Error)

	got := newOverdue(t, db, t0, 10)
	require.Len(t, got, 2, "not the young bill, not the paid one, not the one that predates collection")
	assert.Equal(t, older.ID, got[0].BillID, "oldest first")
	assert.Equal(t, old.ID, got[1].BillID)
	assert.Equal(t, domain.DunningCase{
		DunningRecord: domain.DunningRecord{BillID: older.ID, BillingAccountID: "c1"}, Currency: "EUR", BillDate: older.BillDate, AmountDue: 11998,
	}, got[0])
	assert.Len(t, newOverdue(t, db, t0, 1), 1, "the limit")

	require.True(t, start(t, db, got[0], t0))
	assert.Len(t, newOverdue(t, db, t0, 10), 1, "a bill with a record is no longer new")
}

func TestNewOverdue_AConsentRefusedBillIsChasedLikeAnyOther(t *testing.T) {
	db := newDB(t)
	b := unpaid("c1", "2026-11")
	require.NoError(t, create(t, db, b))
	require.NoError(t, db.Exec(`UPDATE bill_collections SET state = 'skipped', failure_reason = 'noConsent' WHERE bill_id = ?`, b.ID).Error)
	assert.Len(t, newOverdue(t, db, t0, 10), 1, "the bill was never charged for lack of consent, so it is the customer who has to pay it")
}

func TestStartDunning_RecordsTheBillOnceAndAppearsOnTheBill(t *testing.T) {
	db := newDB(t)
	b := unpaid("c1", "2026-11")
	require.NoError(t, create(t, db, b))
	c := domain.DunningCase{DunningRecord: domain.DunningRecord{BillID: b.ID, BillingAccountID: "c1", OverdueAt: t0.Add(24 * time.Hour)}}

	assert.True(t, start(t, db, c, t0))
	assert.False(t, start(t, db, c, t0.Add(time.Hour)), "the primary key: a second replica records nothing")

	got, err := repository.NewRepo(db).GetBill(context.Background(), b.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Dunning)
	assert.Equal(t, domain.DunningOverdue, got.Dunning.State)
	assert.Equal(t, t0.Add(24*time.Hour), got.Dunning.OverdueAt)
	assert.Zero(t, got.Dunning.RemindersSent)
	assert.True(t, got.Dunning.SuspensionRequestedAt.IsZero())
	assert.Equal(t, domain.StateNew, got.State, "TMF678 state is untouched")

	bills, _, err := repository.NewRepo(db).ListBills(context.Background(), "c1", 0, 10)
	require.NoError(t, err)
	assert.Equal(t, domain.DunningOverdue, bills[0].Dunning.State)
	assert.ErrorContains(t, db.Exec(`UPDATE bill_dunning SET state = 'resolved'`).Error, "bill_dunning_resolved_chk", "resolved says when")
	assert.ErrorContains(t, db.Exec(`UPDATE bill_dunning SET state = 'weird'`).Error, "check constraint")
}

func TestDunningMoves_AreGuardedSoEachHappensOnce(t *testing.T) {
	db := newDB(t)
	b, other := unpaid("c1", "2026-11"), unpaid("c1", "2026-12")
	require.NoError(t, create(t, db, b, other))
	for _, id := range []string{b.ID, other.ID} {
		require.True(t, start(t, db, domain.DunningCase{DunningRecord: domain.DunningRecord{BillID: id, BillingAccountID: "c1", OverdueAt: t0}}, t0))
	}
	step := func(f func(r *repository.Repo, ctx context.Context) (bool, error)) bool {
		var ok bool
		require.NoError(t, dun(t, db, func(r *repository.Repo, ctx context.Context) (err error) {
			ok, err = f(r, ctx)
			return err
		}))
		return ok
	}
	at := t0.Add(time.Hour)

	assert.True(t, step(func(r *repository.Repo, ctx context.Context) (bool, error) {
		return r.RecordReminder(ctx, b.ID, 0, 2, at)
	}))
	assert.False(t, step(func(r *repository.Repo, ctx context.Context) (bool, error) {
		return r.RecordReminder(ctx, b.ID, 0, 1, at)
	}), "the count moved: the late replica does nothing")
	assert.True(t, step(func(r *repository.Repo, ctx context.Context) (bool, error) { return r.RequestSuspension(ctx, b.ID, at) }))
	assert.False(t, step(func(r *repository.Repo, ctx context.Context) (bool, error) { return r.RequestSuspension(ctx, b.ID, at) }), "once")
	assert.False(t, step(func(r *repository.Repo, ctx context.Context) (bool, error) { return r.Reopen(ctx, b.ID, at) }), "not resolved")

	var resolved bool
	var remaining int
	require.NoError(t, dun(t, db, func(r *repository.Repo, ctx context.Context) (err error) {
		resolved, remaining, err = r.Resolve(ctx, "c1", b.ID, at)
		return err
	}))
	assert.True(t, resolved)
	assert.Equal(t, 1, remaining, "the other bill of the account is still overdue")
	require.NoError(t, dun(t, db, func(r *repository.Repo, ctx context.Context) (err error) {
		resolved, remaining, err = r.Resolve(ctx, "c1", b.ID, at)
		return err
	}))
	assert.False(t, resolved, "resolved once")
	assert.Zero(t, remaining)
	assert.False(t, step(func(r *repository.Repo, ctx context.Context) (bool, error) {
		return r.RecordReminder(ctx, b.ID, 2, 3, at)
	}), "not overdue any more")

	got, err := repository.NewRepo(db).GetBill(context.Background(), b.ID)
	require.NoError(t, err)
	d := got.Dunning
	assert.Equal(t, domain.DunningResolved, d.State)
	assert.Equal(t, 2, d.RemindersSent)
	assert.Equal(t, at, d.LastReminderAt)
	assert.Equal(t, at, d.SuspensionRequestedAt)
	assert.Equal(t, at, d.ResolvedAt)

	assert.True(t, step(func(r *repository.Repo, ctx context.Context) (bool, error) {
		return r.Reopen(ctx, b.ID, at.Add(time.Hour))
	}))
	got, err = repository.NewRepo(db).GetBill(context.Background(), b.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.DunningOverdue, got.Dunning.State)
	assert.True(t, got.Dunning.ResolvedAt.IsZero())
	assert.True(t, got.Dunning.SuspensionRequestedAt.IsZero(), "a new suspension can be asked for")
	assert.Equal(t, 2, got.Dunning.RemindersSent, "reminders already sent stay counted")
}

func TestOpenCases_AreTheOverdueRecordsAndTheResolvedOnesThatOweMoneyAgain(t *testing.T) {
	db := newDB(t)
	overdue, paid, reversed := unpaid("c1", "2026-10"), unpaid("c1", "2026-11"), unpaid("c2", "2026-12")
	overdue.BillDate, paid.BillDate, reversed.BillDate = t0, t0.Add(time.Hour), t0.Add(2*time.Hour)
	require.NoError(t, create(t, db, overdue, paid, reversed))
	for _, b := range []domain.Bill{overdue, paid, reversed} {
		require.True(t, start(t, db, domain.DunningCase{DunningRecord: domain.DunningRecord{BillID: b.ID, BillingAccountID: b.BillingAccountID, OverdueAt: b.BillDate}}, t0))
	}
	for _, id := range []string{paid.ID, reversed.ID} {
		require.NoError(t, db.Exec(`UPDATE bill_dunning SET state = 'resolved', resolved_at = now() WHERE bill_id = ?`, id).Error)
	}
	require.NoError(t, db.Exec(`UPDATE bills SET paid_minor = gross_minor WHERE id = ?`, paid.ID).Error)

	got := openCases(t, db)
	require.Len(t, got, 2, "the paid, resolved bill is closed")
	byID := map[string]domain.DunningCase{got[0].BillID: got[0], got[1].BillID: got[1]}
	assert.Less(t, got[0].BillID, got[1].BillID, "by bill id")
	assert.Equal(t, domain.DunningOverdue, byID[overdue.ID].State)
	assert.Equal(t, int64(11998), byID[overdue.ID].AmountDue)
	assert.Equal(t, "EUR", byID[overdue.ID].Currency)
	assert.Equal(t, overdue.BillDate, byID[overdue.ID].BillDate)
	assert.Equal(t, domain.DunningResolved, byID[reversed.ID].State, "it owes money again: the plan reopens it")
	assert.NotContains(t, byID, paid.ID)
}

func TestOpenCases_ArePagedByBillIDSoABacklogIsNeverLoadedWhole(t *testing.T) {
	db := newDB(t)
	var ids []string
	for _, period := range []string{"2026-07", "2026-08", "2026-09", "2026-10", "2026-11"} {
		b := unpaid("c1", period)
		require.NoError(t, create(t, db, b))
		require.True(t, start(t, db, domain.DunningCase{DunningRecord: domain.DunningRecord{BillID: b.ID, BillingAccountID: "c1", OverdueAt: t0}}, t0))
		ids = append(ids, b.ID)
	}
	sort.Strings(ids)
	r := repository.NewRepo(db)
	var seen []string
	after := ""
	pages := 0
	for {
		page, err := r.OpenCases(context.Background(), after, 2)
		require.NoError(t, err)
		require.LessOrEqual(t, len(page), 2, "a page is bounded by the limit")
		for _, c := range page {
			seen = append(seen, c.BillID)
		}
		pages++
		if len(page) < 2 {
			break
		}
		after = page[len(page)-1].BillID
	}
	assert.Equal(t, ids, seen, "every case once, in bill id order")
	assert.Equal(t, 3, pages)
}

func TestCreateBills_EveryIssuedBillGetsItsCollectionInTheSameTransaction(t *testing.T) {
	db := newDB(t)
	a, b := unpaid("c1", "2026-10"), bill("c2", "2026-11", "EUR", uuid.NewString())
	require.NoError(t, create(t, db, a, b))
	var withoutCollection int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM bills b LEFT JOIN bill_collections c ON c.bill_id = b.id WHERE c.bill_id IS NULL`).Scan(&withoutCollection).Error)
	assert.Zero(t, withoutCollection, "NewOverdue joins bill_collections: a bill without a row would never be chased")
	assert.Len(t, newOverdue(t, db, t0.Add(time.Hour), 10), 1, "the unpaid bill is found through its collection row")
}

func TestDunningRepo_FailsOutsideATransactionAndOnABrokenDatabase(t *testing.T) {
	db := newDB(t)
	r := repository.NewRepo(db)
	ctx := context.Background()
	_, err := r.StartDunning(ctx, domain.DunningCase{}, t0)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	_, err = r.Reopen(ctx, "x", t0)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	_, _, err = r.Resolve(ctx, "c1", "x", t0)
	assert.ErrorIs(t, err, repository.ErrNoTransaction)

	// Resolve counts the account's overdue bills in the same transaction: a database that fails
	// there fails the call after the move.
	b := unpaid("c1", "2026-11")
	require.NoError(t, create(t, db, b))
	require.True(t, start(t, db, domain.DunningCase{DunningRecord: domain.DunningRecord{BillID: b.ID, BillingAccountID: "c1", OverdueAt: t0}}, t0))
	require.NoError(t, db.Exec(`ALTER TABLE bill_dunning RENAME COLUMN billing_account_id TO account`).Error)
	assert.Error(t, dun(t, db, func(r *repository.Repo, ctx context.Context) error {
		_, _, err := r.Resolve(ctx, "c1", b.ID, t0)
		return err
	}))

	require.NoError(t, db.Exec(`DROP TABLE bill_dunning`).Error)
	_, err = r.NewOverdue(ctx, t0, 1)
	assert.Error(t, err)
	_, err = r.OpenCases(ctx, "", 1)
	assert.Error(t, err)
	_, err = r.GetBill(ctx, b.ID)
	assert.Error(t, err, "a bill is read with its dunning record")
}

func TestMigration12_AddsOnlyTheDunningTableAndItsDownFileIsLossyAndLocksBriefly(t *testing.T) {
	url := newDatabaseURL(t)
	require.NoError(t, repository.Steps(url, 11))
	db := openDB(t, url)
	b := unpaid("c1", "2026-11")
	require.NoError(t, create(t, db, b))
	require.NoError(t, repository.Migrate(url))
	var n int64
	require.NoError(t, db.Raw(`SELECT count(*) FROM bill_dunning`).Scan(&n).Error)
	assert.Zero(t, n, "existing bills get no record: dunning finds them by the schedule")
	got, err := repository.NewRepo(db).GetBill(context.Background(), b.ID)
	require.NoError(t, err)
	assert.Nil(t, got.Dunning)

	for _, f := range []string{"migrations/000012_bill_dunning.up.sql", "migrations/000012_bill_dunning.down.sql"} {
		raw, err := os.ReadFile(f)
		require.NoError(t, err)
		assert.True(t, strings.HasPrefix(string(raw), "SET LOCAL lock_timeout = '5s';"), f+": MIGRATIONS.md s.3 and s.5 item 5")
	}
	raw, err := os.ReadFile("migrations/000012_bill_dunning.down.sql")
	require.NoError(t, err)
	assert.Contains(t, string(raw), "-- LOSSY: ")
	require.NoError(t, repository.Steps(url, -2))
	require.NoError(t, db.Raw(`SELECT count(*) FROM information_schema.tables WHERE table_name = 'bill_dunning'`).Scan(&n).Error)
	assert.Zero(t, n)
}
