package repository_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

func visit(orderID, workOrderID string) domain.Installation {
	return domain.NewInstallation(domain.InstallationCommand{OrderID: orderID, WorkOrderID: workOrderID, CompletedAt: t0}, t0.Add(time.Minute))
}

func TestRecordInstallation_TheFirstVisitStands(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	var first, second bool
	require.NoError(t, f.run(func(ctx context.Context) (err error) {
		first, err = f.repo.RecordInstallation(ctx, visit("po-1", "wo-1"))
		return err
	}))
	require.NoError(t, f.run(func(ctx context.Context) (err error) {
		second, err = f.repo.RecordInstallation(ctx, visit("po-1", "wo-2"))
		return err
	}))
	assert.True(t, first)
	assert.False(t, second, "a second visit of the product order inserts nothing")

	var got repository.InstallationModel
	require.NoError(t, f.db.First(&got, "order_id = ?", "po-1").Error)
	assert.Equal(t, "wo-1", got.WorkOrderID)
	assert.True(t, got.CompletedAt.Equal(t0))
	assert.True(t, got.RecordedAt.Equal(t0.Add(time.Minute)))

	recorded, err := f.repo.InstallationRecorded(ctx, "po-1")
	require.NoError(t, err)
	assert.True(t, recorded)
	recorded, err = f.repo.InstallationRecorded(ctx, "po-2")
	require.NoError(t, err)
	assert.False(t, recorded)

	var n int64
	require.NoError(t, f.db.Table("audit.logged_actions").Where("table_name = ?", "installations").Count(&n).Error)
	assert.EqualValues(t, 1, n, "the insert is audited")
}

// orderOf stores an order of the product order (its orderId) under the external id.
func orderOf(t *testing.T, f fixture, external, productOrder string) domain.Order {
	t.Helper()
	r := request(external)
	r.OrderID = productOrder
	o, _ := create(t, f.repo, f.run, domain.NewOrder(r, t0))
	return o
}

func TestLockOrdersOfProduct_FindsTheOrderAndItsRetriesWhateverTheirState(t *testing.T) {
	f := newFixture(t)
	own := orderOf(t, f, "po-1", "po-1")
	retry := orderOf(t, f, "po-1:retry:t-1", "po-1")
	rest := orderOf(t, f, "po-rest", "") // stored over REST: no orderId, the external id is the product order's
	orderOf(t, f, "po-other", "po-other")
	require.NoError(t, f.db.Exec(`UPDATE service_orders SET state = 'cancelled' WHERE id = ?`, retry.ID).Error)

	require.NoError(t, f.run(func(ctx context.Context) error {
		got, err := f.repo.LockOrdersOfProduct(ctx, "po-1")
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.ElementsMatch(t, []string{own.ID, retry.ID}, []string{got[0].ID, got[1].ID})
		assert.Len(t, got[0].Items, 2, "with their items")

		got, err = f.repo.LockOrdersOfProduct(ctx, "po-rest")
		require.NoError(t, err)
		require.Len(t, got, 1)
		assert.Equal(t, rest.ID, got[0].ID)

		none, err := f.repo.LockOrdersOfProduct(ctx, "po-nobody")
		require.NoError(t, err)
		assert.Empty(t, none)
		return nil
	}))
}

func TestAwaitingInstallation_MarkListAndLock(t *testing.T) {
	f := newFixture(t)
	waiting := startedOrder(t, f, "waits", t0)
	fresh := startedOrder(t, f, "fresh", t0)
	startedOrder(t, f, "never-marked", t0)
	mark := func(id string, at time.Time) {
		require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.MarkAwaitingInstallation(ctx, id, at) }))
	}
	mark(waiting.ID, t0)
	mark(fresh.ID, t0.Add(2*time.Hour))
	cutoff := t0.Add(time.Hour)

	ids, err := f.repo.ListAwaitingInstallationSince(context.Background(), cutoff, 10)
	require.NoError(t, err)
	assert.Equal(t, []string{waiting.ID}, ids, "only a marked order that waited past the cutoff")
	ids, err = f.repo.ListAwaitingInstallationSince(context.Background(), t0.Add(3*time.Hour), 1)
	require.NoError(t, err)
	assert.Equal(t, []string{waiting.ID}, ids, "oldest first, at most the limit")

	require.NoError(t, f.run(func(ctx context.Context) error {
		got, err := f.repo.LockAwaitingInstallationSince(ctx, waiting.ID, cutoff)
		require.NoError(t, err)
		require.NotNil(t, got.AwaitingInstallationSince)
		assert.True(t, got.AwaitingInstallationSince.Equal(t0))
		assert.Len(t, got.Items, 2)
		_, err = f.repo.LockAwaitingInstallationSince(ctx, fresh.ID, cutoff)
		assert.ErrorIs(t, err, domain.ErrNotFound, "not past the cutoff")
		_, err = f.repo.LockAwaitingInstallationSince(ctx, "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11", cutoff)
		assert.ErrorIs(t, err, domain.ErrNotFound, "unknown")
		return nil
	}))

	// An order that left inProgress is neither listed nor locked.
	require.NoError(t, f.db.Exec(`UPDATE service_orders SET state = 'completed' WHERE id = ?`, waiting.ID).Error)
	ids, err = f.repo.ListAwaitingInstallationSince(context.Background(), cutoff, 10)
	require.NoError(t, err)
	assert.Empty(t, ids)
	require.NoError(t, f.run(func(ctx context.Context) error {
		_, err := f.repo.LockAwaitingInstallationSince(ctx, waiting.ID, cutoff)
		assert.ErrorIs(t, err, domain.ErrNotFound)
		return nil
	}))

	err = f.run(func(ctx context.Context) error {
		return f.repo.MarkAwaitingInstallation(ctx, "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11", t0)
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// While one transaction holds the waiting order (the visit being recorded, another replica), the
// monitor's lock attempt returns at once with not found instead of waiting.
func TestLockAwaitingInstallationSince_SkipsARowSomebodyElseHolds(t *testing.T) {
	f := newFixture(t)
	o := startedOrder(t, f, "waits", t0)
	require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.MarkAwaitingInstallation(ctx, o.ID, t0) }))
	tx := f.db.Begin()
	require.NoError(t, tx.Error)
	defer tx.Rollback()
	require.NoError(t, tx.Exec("SELECT 1 FROM service_orders WHERE id = ? FOR UPDATE", o.ID).Error)

	require.NoError(t, f.run(func(ctx context.Context) error {
		_, err := f.repo.LockAwaitingInstallationSince(ctx, o.ID, t0.Add(time.Hour))
		assert.ErrorIs(t, err, domain.ErrNotFound)
		return nil
	}))
}

func TestInstallationRepo_WritesNeedATransactionAndReportFailures(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	o := startedOrder(t, f, "waits", t0)

	_, err := f.repo.RecordInstallation(ctx, visit("po-1", "wo-1"))
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, f.repo.MarkAwaitingInstallation(ctx, o.ID, t0), repository.ErrNoTransaction)

	t.Run("read failures", func(t *testing.T) {
		boom := failOn(f.db, "query", "installations")
		_, err := f.repo.InstallationRecorded(ctx, "po-1")
		assert.ErrorIs(t, err, boom)
	})
	t.Run("order read failures", func(t *testing.T) {
		boom := failOn(f.db, "query", "service_orders")
		err := f.run(func(ctx context.Context) error { _, err := f.repo.LockOrdersOfProduct(ctx, "po-1"); return err })
		assert.ErrorIs(t, err, boom)
		_, err = f.repo.ListAwaitingInstallationSince(ctx, t0, 1)
		assert.ErrorIs(t, err, boom)
		err = f.run(func(ctx context.Context) error {
			_, err := f.repo.LockAwaitingInstallationSince(ctx, o.ID, t0)
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("the items cannot be read", func(t *testing.T) {
		f := newFixture(t)
		o := startedOrder(t, f, "waits", t0)
		require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.MarkAwaitingInstallation(ctx, o.ID, t0) }))
		boom := failOn(f.db, "query", "service_order_items")
		err := f.run(func(ctx context.Context) error {
			_, err := f.repo.LockAwaitingInstallationSince(ctx, o.ID, t0.Add(time.Hour))
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("create and update failures", func(t *testing.T) {
		boom := failOn(f.db, "create", "installations")
		err := f.run(func(ctx context.Context) error {
			_, err := f.repo.RecordInstallation(ctx, visit("po-1", "wo-1"))
			return err
		})
		assert.ErrorIs(t, err, boom)
		boom = failOn(f.db, "update", "service_orders")
		err = f.run(func(ctx context.Context) error { return f.repo.MarkAwaitingInstallation(ctx, o.ID, t0) })
		assert.ErrorIs(t, err, boom)
	})
}

func TestTheSwitchToTheSystemUserFailingFailsTheInstallationReads(t *testing.T) {
	f := newEraseFixture(t)
	o := f.order(t, "ext-1", "cust-1", "staff-1")
	require.NoError(t, f.db.Exec(`UPDATE service_orders SET state = 'inProgress', started_at = ?, installation_wait_since = ? WHERE id = ?`, t0, t0, o.ID).Error)
	_, err := f.erase(t, "cust-1")
	require.NoError(t, err)

	// As the system: the customer is a tombstone, so the audit user is switched.
	require.NoError(t, f.runAs(t, "cust-user", func(ctx context.Context) error {
		got, err := f.repo.LockOrdersOfProduct(ctx, "po-ext-1")
		require.NoError(t, err)
		require.Len(t, got, 1)
		got[0].State = domain.StateFailed
		return f.repo.SaveTransition(ctx, got[0])
	}))
	var u string
	require.NoError(t, f.db.Raw(`SELECT user_name FROM audit.logged_actions WHERE table_name = 'service_orders' AND action = 'U' ORDER BY action_tstamp_clk DESC LIMIT 1`).Scan(&u).Error)
	assert.Equal(t, "system.service-ordering", u)

	require.NoError(t, f.db.Exec(`UPDATE service_orders SET state = 'inProgress' WHERE id = ?`, o.ID).Error)
	boom := failSystemSwitch(f.db)
	err = f.runAs(t, "u", func(ctx context.Context) error { _, err := f.repo.LockOrdersOfProduct(ctx, "po-ext-1"); return err })
	assert.ErrorIs(t, err, boom)
	err = f.runAs(t, "u", func(ctx context.Context) error {
		_, err := f.repo.LockAwaitingInstallationSince(ctx, o.ID, t0.Add(time.Hour))
		return err
	})
	assert.ErrorIs(t, err, boom)
}
