package repository_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

var t0 = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

func request(external string) domain.OrderRequest {
	return domain.OrderRequest{
		ExternalID: external, OrderID: "po-" + external, SagaID: "saga-1", CustomerID: "cust-1",
		Items: []domain.ItemRequest{
			{
				ID: "i1.1", ProductOrderItemID: "i1", OfferingID: "PO_FIBER", SpecificationID: "CFS_HSI",
				SpecificationType: "CustomerFacingServiceSpecification",
				Characteristics:   []domain.Characteristic{{Name: "ProfileID", Value: "PROFILE_1G_GOLD"}, {Name: "QoS", Value: "BE"}},
				Relationships:     []domain.Relationship{{Type: "reliesOn", ItemID: "i1.2"}},
			},
			{ID: "i1.2", ProductOrderItemID: "i1", SpecificationID: "RFS_GPON", SpecificationType: "ResourceFacingServiceSpecification"},
		},
	}
}

func create(t *testing.T, repo *repository.Repo, run func(func(context.Context) error) error, o domain.Order) (domain.Order, bool) {
	t.Helper()
	var stored domain.Order
	var inserted bool
	require.NoError(t, run(func(ctx context.Context) error {
		var err error
		stored, inserted, err = repo.CreateOrder(ctx, o)
		return err
	}))
	return stored, inserted
}

type fixture struct {
	db   *gorm.DB
	repo *repository.Repo
	run  func(func(context.Context) error) error
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	db := newDB(t)
	tm := repository.NewTransactionManager(db)
	return fixture{
		db:   db,
		repo: repository.NewRepo(db),
		run:  func(fn func(context.Context) error) error { return tm.Run(context.Background(), fn) },
	}
}

func TestCreateOrderAndFind(t *testing.T) {
	f := newFixture(t)
	o := domain.NewOrder(request("ext-1"), t0)

	stored, inserted := create(t, f.repo, f.run, o)

	assert.True(t, inserted)
	assert.Equal(t, o, stored)
	for _, ref := range []domain.OrderRef{{ID: o.ID}, {ExternalID: "ext-1"}} {
		got, err := f.repo.FindOrder(context.Background(), ref, false)
		require.NoError(t, err)
		assert.Equal(t, o, got, "the order round-trips with its items, characteristics and relationships")
	}
}

func TestCreateOrder_RepeatedExternalIDReturnsTheStoredOrder(t *testing.T) {
	f := newFixture(t)
	first := domain.NewOrder(request("ext-1"), t0)
	create(t, f.repo, f.run, first)

	again, inserted := create(t, f.repo, f.run, domain.NewOrder(request("ext-1"), t0.Add(time.Hour)))

	assert.False(t, inserted)
	assert.Equal(t, first, again)
}

func TestCreateOrder_NeedsATransaction(t *testing.T) {
	f := newFixture(t)
	_, _, err := f.repo.CreateOrder(context.Background(), domain.NewOrder(request("ext-1"), t0))
	assert.ErrorIs(t, err, repository.ErrNoTransaction)
	assert.ErrorIs(t, f.repo.SaveTransition(context.Background(), domain.Order{}), repository.ErrNoTransaction)
}

func TestFindOrder_NotFound(t *testing.T) {
	f := newFixture(t)
	for _, ref := range []domain.OrderRef{{ID: "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11"}, {ExternalID: "nobody"}} {
		_, err := f.repo.FindOrder(context.Background(), ref, false)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	}
}

func TestSaveTransition(t *testing.T) {
	f := newFixture(t)
	o := domain.NewOrder(request("ext-1"), t0)
	create(t, f.repo, f.run, o)

	require.NoError(t, f.run(func(ctx context.Context) error {
		locked, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, true)
		require.NoError(t, err)
		_, err = locked.Transition(domain.StateInProgress, "", t0.Add(time.Minute))
		require.NoError(t, err)
		_, err = locked.Transition(domain.StateFailed, "no capacity", t0.Add(2*time.Minute))
		require.NoError(t, err)
		return f.repo.SaveTransition(ctx, locked)
	}))

	got, err := f.repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "no capacity", got.Reason)
	require.NotNil(t, got.StartedAt)
	assert.Equal(t, t0.Add(time.Minute), *got.StartedAt)
	assert.Equal(t, t0.Add(2*time.Minute), got.UpdatedAt)
	for _, it := range got.Items {
		assert.Equal(t, domain.StateFailed, it.State)
	}
}

func TestSaveTransition_UnknownOrder(t *testing.T) {
	f := newFixture(t)
	err := f.run(func(ctx context.Context) error {
		return f.repo.SaveTransition(ctx, domain.NewOrder(request("ext-1"), t0))
	})
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

// lockTestTimeout bounds every wait of the lock test.
const lockTestTimeout = 30 * time.Second

func TestConcurrentTransitionsTakeTurns(t *testing.T) {
	f := newFixture(t)
	o := domain.NewOrder(request("ext-1"), t0)
	create(t, f.repo, f.run, o)

	holding, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	letGo := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(letGo)
	var released atomic.Bool

	first := make(chan error, 1)
	go func() {
		first <- f.run(func(ctx context.Context) error {
			if _, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, true); err != nil {
				return err
			}
			close(holding)
			select {
			case <-release:
				return nil
			case <-time.After(lockTestTimeout):
				return errors.New("the test never released the first transaction")
			}
		})
	}()
	select {
	case <-holding:
	case err := <-first:
		t.Fatalf("the first transaction ended before it held the lock: %v", err)
	case <-time.After(lockTestTimeout):
		letGo()
		t.Fatal("timed out waiting for the first transaction to lock the order")
	}

	type outcome struct {
		err          error
		afterRelease bool
	}
	second := make(chan outcome, 1)
	go func() {
		err := f.run(func(ctx context.Context) error {
			_, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, true)
			second <- outcome{err: err, afterRelease: released.Load()}
			return err
		})
		if err != nil {
			second <- outcome{err: err}
		}
	}()

	// Deterministic negative case: the second backend shows up in pg_stat_activity waiting for a
	// lock (and has not returned) while the first still holds the row.
	deadline := time.Now().Add(lockTestTimeout)
	for {
		var waiting int
		require.NoError(t, f.db.Raw("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting).Error)
		if waiting > 0 {
			break
		}
		select {
		case got := <-second:
			letGo()
			t.Fatalf("the second reader got the row while the first held its lock (err %v)", got.err)
		default:
		}
		if time.Now().After(deadline) {
			letGo()
			t.Fatal("timed out waiting for the second transaction to wait for the row lock")
		}
		time.Sleep(5 * time.Millisecond)
	}

	released.Store(true)
	letGo()
	select {
	case err := <-first:
		require.NoError(t, err)
	case <-time.After(lockTestTimeout):
		t.Fatal("timed out waiting for the first transaction to finish")
	}
	select {
	case got := <-second:
		require.NoError(t, got.err)
		assert.True(t, got.afterRelease, "the second reader waited for the first transaction")
	case <-time.After(lockTestTimeout):
		t.Fatal("timed out waiting for the second transaction to get the row")
	}
}

func TestListOrders(t *testing.T) {
	f := newFixture(t)
	var ids []string
	for i, ext := range []string{"ext-a", "ext-b", "ext-c"} {
		o := domain.NewOrder(request(ext), t0.Add(time.Duration(i)*time.Minute))
		create(t, f.repo, f.run, o)
		ids = append(ids, o.ID)
	}
	require.NoError(t, f.run(func(ctx context.Context) error {
		o, err := f.repo.FindOrder(ctx, domain.OrderRef{ExternalID: "ext-b"}, true)
		require.NoError(t, err)
		_, err = o.Transition(domain.StateInProgress, "", t0.Add(time.Hour))
		require.NoError(t, err)
		return f.repo.SaveTransition(ctx, o)
	}))
	ctx := context.Background()

	all, total, err := f.repo.ListOrders(ctx, domain.OrderFilter{Limit: 10})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, all, 3)
	assert.Equal(t, []string{ids[2], ids[1], ids[0]}, []string{all[0].ID, all[1].ID, all[2].ID}, "newest first")
	assert.Len(t, all[0].Items, 2)

	page, total, err := f.repo.ListOrders(ctx, domain.OrderFilter{Offset: 1, Limit: 1})
	require.NoError(t, err)
	assert.EqualValues(t, 3, total)
	require.Len(t, page, 1)
	assert.Equal(t, ids[1], page[0].ID)

	byState, total, err := f.repo.ListOrders(ctx, domain.OrderFilter{State: "inProgress", Limit: 10})
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	assert.Equal(t, ids[1], byState[0].ID)

	byExt, _, err := f.repo.ListOrders(ctx, domain.OrderFilter{ExternalID: "ext-c", Limit: 10})
	require.NoError(t, err)
	require.Len(t, byExt, 1)

	byOrder, _, err := f.repo.ListOrders(ctx, domain.OrderFilter{OrderID: "po-ext-a", Limit: 10})
	require.NoError(t, err)
	require.Len(t, byOrder, 1)
	assert.Equal(t, ids[0], byOrder[0].ID)

	none, total, err := f.repo.ListOrders(ctx, domain.OrderFilter{State: "failed", Limit: 10})
	require.NoError(t, err)
	assert.Empty(t, none)
	assert.NotNil(t, none, "an empty page is [], not null")
	assert.Zero(t, total)
}

func TestItemModel_BadStoredDocuments(t *testing.T) {
	good := []byte("[]")
	_, err := repository.OrderItemModel{Characteristics: []byte("{"), Relationships: good}.ToDomain()
	assert.Error(t, err)
	_, err = repository.OrderItemModel{Characteristics: good, Relationships: []byte("{")}.ToDomain()
	assert.Error(t, err)
}

func TestDatabaseConstraints(t *testing.T) {
	db := newDB(t)
	exec := func(sql string, args ...any) error { return db.Exec(sql, args...).Error }
	id := "2b0f2d8e-6c63-4b0e-9f3a-0d2a1c1b7a11"

	assert.Error(t, exec("INSERT INTO service_orders (id, external_id, state) VALUES (?, 'x', 'paused')", id), "unknown state")
	require.NoError(t, exec("INSERT INTO service_orders (id, external_id, state) VALUES (?, 'x', 'acknowledged')", id))
	assert.Error(t, exec("INSERT INTO service_orders (id, external_id, state) VALUES (gen_random_uuid(), 'x', 'acknowledged')"), "one order per external id")
	assert.Error(t, exec("INSERT INTO service_order_items (service_order_id, item_id, position, action, specification_id, state) VALUES (?, 'a', 0, 'delete', 'S', 'acknowledged')", id), "unknown action")
	assert.Error(t, exec("INSERT INTO service_order_items (service_order_id, item_id, position, action, specification_id, state) VALUES (?, 'a', 0, 'add', 'S', 'paused')", id), "unknown item state")
	require.NoError(t, exec("INSERT INTO service_order_items (service_order_id, item_id, position, action, specification_id, state) VALUES (?, 'a', 0, 'add', 'S', 'acknowledged')", id))
	assert.Error(t, exec("INSERT INTO service_order_items (service_order_id, item_id, position, action, specification_id, state) VALUES (?, 'a', 1, 'add', 'S', 'acknowledged')", id), "an item id once per order")
}

func TestRepositoryFailures(t *testing.T) {
	ctx := context.Background()
	stored := func(t *testing.T) (fixture, domain.Order) {
		f := newFixture(t)
		o := domain.NewOrder(request("ext-1"), t0)
		create(t, f.repo, f.run, o)
		return f, o
	}

	t.Run("insert of the order", func(t *testing.T) {
		f := newFixture(t)
		boom := failOn(f.db, "create", "service_orders")
		err := f.run(func(ctx context.Context) error {
			_, _, err := f.repo.CreateOrder(ctx, domain.NewOrder(request("ext-1"), t0))
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("insert of the items rolls the order back", func(t *testing.T) {
		f := newFixture(t)
		boom := failOn(f.db, "create", "service_order_items")
		err := f.run(func(ctx context.Context) error {
			_, _, err := f.repo.CreateOrder(ctx, domain.NewOrder(request("ext-1"), t0))
			return err
		})
		assert.ErrorIs(t, err, boom)
		_, findErr := f.repo.FindOrder(ctx, domain.OrderRef{ExternalID: "ext-1"}, false)
		assert.ErrorIs(t, findErr, domain.ErrNotFound)
	})
	t.Run("read of the stored order of a duplicate", func(t *testing.T) {
		f, _ := stored(t)
		boom := failOn(f.db, "query", "service_orders")
		err := f.run(func(ctx context.Context) error {
			_, _, err := f.repo.CreateOrder(ctx, domain.NewOrder(request("ext-1"), t0))
			return err
		})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("find: the order row", func(t *testing.T) {
		f, o := stored(t)
		boom := failOn(f.db, "query", "service_orders")
		_, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, false)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("find: the items", func(t *testing.T) {
		f, o := stored(t)
		boom := failOn(f.db, "query", "service_order_items")
		_, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, false)
		assert.ErrorIs(t, err, boom)
	})
	t.Run("find: a stored item that cannot be read", func(t *testing.T) {
		f, o := stored(t)
		require.NoError(t, f.db.Exec("UPDATE service_order_items SET characteristics = '{}'").Error)
		_, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, false)
		assert.Error(t, err)
	})
	t.Run("save: the order", func(t *testing.T) {
		f, o := stored(t)
		boom := failOn(f.db, "update", "service_orders")
		err := f.run(func(ctx context.Context) error { return f.repo.SaveTransition(ctx, o) })
		assert.ErrorIs(t, err, boom)
	})
	t.Run("save: the items", func(t *testing.T) {
		f, o := stored(t)
		boom := failOn(f.db, "update", "service_order_items")
		err := f.run(func(ctx context.Context) error { return f.repo.SaveTransition(ctx, o) })
		assert.ErrorIs(t, err, boom)
	})
	t.Run("list: count", func(t *testing.T) {
		f, _ := stored(t)
		boom := failOn(f.db, "query", "service_orders")
		_, _, err := f.repo.ListOrders(ctx, domain.OrderFilter{Limit: 10})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("list: rows", func(t *testing.T) {
		f, _ := stored(t)
		boom := errors.New("page failed")
		require.NoError(t, f.db.Callback().Query().Before("gorm:query").Register("fail:page", func(tx *gorm.DB) {
			if _, isCount := tx.Statement.Dest.(*int64); !isCount && tx.Statement.Table == "service_orders" {
				_ = tx.AddError(boom)
			}
		}))
		_, _, err := f.repo.ListOrders(ctx, domain.OrderFilter{Limit: 10})
		assert.ErrorIs(t, err, boom)
	})
	t.Run("list: items", func(t *testing.T) {
		f, _ := stored(t)
		boom := failOn(f.db, "query", "service_order_items")
		_, _, err := f.repo.ListOrders(ctx, domain.OrderFilter{Limit: 10})
		assert.ErrorIs(t, err, boom)
	})
}

func TestProductCancel_IsRecordedOnceAndAuditedAndReadBack(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	known, err := f.repo.ProductCancelled(ctx, "po-9")
	require.NoError(t, err)
	assert.False(t, known)

	for _, at := range []time.Time{t0, t0.Add(time.Hour)} {
		require.NoError(t, f.run(func(ctx context.Context) error { return f.repo.RecordProductCancel(ctx, "po-9", at) }))
	}

	known, err = f.repo.ProductCancelled(ctx, "po-9")
	require.NoError(t, err)
	assert.True(t, known)
	other, err := f.repo.ProductCancelled(ctx, "po-10")
	require.NoError(t, err)
	assert.False(t, other)
	var row repository.ProductCancelModel
	require.NoError(t, f.db.First(&row, "external_id = ?", "po-9").Error)
	assert.True(t, row.CancelledAt.Equal(t0), "a repeat keeps the first record")
	var n int64
	require.NoError(t, f.db.Table("audit.logged_actions").Where("table_name = ?", "cancelled_product_orders").Count(&n).Error)
	assert.EqualValues(t, 1, n)
}

func TestProductCancel_AndTheExternalIDLockNeedATransaction(t *testing.T) {
	f := newFixture(t)
	assert.ErrorIs(t, f.repo.RecordProductCancel(context.Background(), "po-9", t0), repository.ErrNoTransaction)
	assert.ErrorIs(t, f.repo.LockExternalID(context.Background(), "po-9"), repository.ErrNoTransaction)
}

func TestLockExternalID_ASecondTransactionWaitsForTheFirstToEnd(t *testing.T) {
	f := newFixture(t)
	held, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- f.run(func(ctx context.Context) error {
			if err := f.repo.LockExternalID(ctx, "po-9"); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	var other, same atomic.Bool
	second := make(chan error, 1)
	go func() {
		second <- f.run(func(ctx context.Context) error {
			if err := f.repo.LockExternalID(ctx, "po-10"); err != nil {
				return err
			}
			other.Store(true)
			if err := f.repo.LockExternalID(ctx, "po-9"); err != nil {
				return err
			}
			same.Store(true)
			return nil
		})
	}()

	require.Eventually(t, other.Load, 10*time.Second, 5*time.Millisecond, "another external id is not held back")
	var waiting int
	require.Eventually(t, func() bool {
		require.NoError(t, f.db.Raw("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&waiting).Error)
		return waiting == 1
	}, 10*time.Second, 5*time.Millisecond, "the same external id waits")
	assert.False(t, same.Load())
	close(release)

	require.NoError(t, <-first)
	require.NoError(t, <-second)
	assert.True(t, same.Load())
}

func TestProductCancel_StorageFailures(t *testing.T) {
	f := newFixture(t)
	boom := failOn(f.db, "query", "cancelled_product_orders")
	_, err := f.repo.ProductCancelled(context.Background(), "po-9")
	assert.ErrorIs(t, err, boom)

	f = newFixture(t)
	boom = failOn(f.db, "create", "cancelled_product_orders")
	err = f.run(func(ctx context.Context) error { return f.repo.RecordProductCancel(ctx, "po-9", t0) })
	assert.ErrorIs(t, err, boom)

	f = newFixture(t)
	lockBoom := errors.New("no advisory lock")
	require.NoError(t, f.db.Callback().Raw().Before("gorm:raw").Register("fail-lock", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "pg_advisory_xact_lock") {
			_ = tx.AddError(lockBoom)
		}
	}))
	err = f.run(func(ctx context.Context) error { return f.repo.LockExternalID(ctx, "po-9") })
	assert.ErrorIs(t, err, lockBoom)
}

func TestCreateOrder_ADeleteItemKeepsTheItemItTerminates(t *testing.T) {
	f := newFixture(t)
	req := domain.OrderRequest{ExternalID: "term-1", Items: []domain.ItemRequest{
		{ID: "1.1", Action: domain.ActionDelete, SpecificationID: "CFS_HSI", Terminates: &domain.Target{OrderID: "po-1", ItemID: "i1.1"}}}}
	o := domain.NewOrder(req, t0)
	create(t, f.repo, f.run, o)

	got, err := f.repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)

	require.NoError(t, err)
	assert.True(t, got.IsTermination())
	assert.Equal(t, &domain.Target{OrderID: "po-1", ItemID: "i1.1"}, got.Items[0].Terminates)
}

func TestServiceOrderItems_OnlyADeleteTerminatesAndAlwaysNamesItsTarget(t *testing.T) {
	f := newFixture(t)
	o := domain.NewOrder(request("ext-1"), t0)
	create(t, f.repo, f.run, o)
	insert := func(item, action, order, target string) error {
		return f.db.Exec(`INSERT INTO service_order_items (service_order_id, item_id, position, action, specification_id, state, terminates_order_id, terminates_item_id)
			VALUES (?, ?, 9, ?, 'S', 'acknowledged', ?, ?)`, o.ID, item, action, order, target).Error
	}

	assert.NoError(t, insert("d1", "delete", "po-1", "i1.1"))
	assert.Error(t, insert("d2", "delete", "", ""), "a delete names what it terminates")
	assert.Error(t, insert("d3", "add", "po-1", "i1.1"), "an add terminates nothing")
	assert.Error(t, insert("d4", "update", "", ""), "only add and delete")
	assert.NoError(t, insert("a1", "add", "", ""))
}
