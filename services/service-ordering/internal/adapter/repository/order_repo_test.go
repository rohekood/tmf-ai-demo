package repository_test

import (
	"context"
	"errors"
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

func TestConcurrentTransitionsTakeTurns(t *testing.T) {
	f := newFixture(t)
	o := domain.NewOrder(request("ext-1"), t0)
	create(t, f.repo, f.run, o)

	holding, release := make(chan struct{}), make(chan struct{})
	first := make(chan error, 1)
	go func() {
		first <- f.run(func(ctx context.Context) error {
			if _, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, true); err != nil {
				return err
			}
			close(holding)
			<-release
			return nil
		})
	}()
	<-holding
	second := make(chan time.Time, 1)
	go func() {
		_ = f.run(func(ctx context.Context) error {
			_, err := f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, true)
			second <- time.Now()
			return err
		})
	}()
	time.Sleep(300 * time.Millisecond)
	select {
	case <-second:
		t.Fatal("the second reader got the row while the first held its lock")
	default:
	}
	released := time.Now()
	close(release)
	require.NoError(t, <-first)
	assert.False(t, (<-second).Before(released), "the second reader waited for the first transaction")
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
