package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-inventory/internal/adapter/repository"
	"tmf/services/product-inventory/internal/core/domain"

	"github.com/golang-migrate/migrate/v4"
	_ "github.com/golang-migrate/migrate/v4/database/postgres"
	_ "github.com/golang-migrate/migrate/v4/source/file"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gormPostgres "gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// setupDB migrates the test database and returns a handle whose pool is closed with the test.
func setupDB(t *testing.T) *gorm.DB {
	t.Helper()
	dbURL := strings.TrimSpace(dbURL)
	m, err := migrate.New("file://../../../internal/infrastructure/postgres/migrations", dbURL)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })
	_ = m.Up()

	db, err := gorm.Open(gormPostgres.Open(dbURL), &gorm.Config{})
	require.NoError(t, err)
	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

var errInjected = errors.New("injected db failure")

// failWhen registers a callback on db that fails every statement of the given kind that touches
// needle. db comes from setupDB, so the callback only affects the calling test.
func failWhen(t *testing.T, db *gorm.DB, kind, needle string) {
	t.Helper()
	fn := func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), needle) || tx.Statement.Table == needle {
			_ = tx.AddError(errInjected)
		}
	}
	var err error
	switch kind {
	case "create":
		err = db.Callback().Create().Before("gorm:create").Register("fail:create:"+needle, fn)
	case "query":
		err = db.Callback().Query().Before("gorm:query").Register("fail:query:"+needle, fn)
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+needle, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

var t0 = time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

func newProduct(orderID, itemID, customer string, at time.Time) domain.Product {
	return domain.Product{
		ID: uuid.NewString(), OrderID: orderID, OrderItemID: itemID, SagaID: uuid.NewString(),
		CustomerID: customer, OfferingID: "off-1", Quantity: 2, Status: domain.StatusCreated, CreatedAt: at,
	}
}

func TestCreateProducts_StoresAndReadsBack(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	p := newProduct(uuid.NewString(), "i1", "cust-"+uuid.NewString(), t0)

	require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{p}))

	got, err := repo.GetProduct(context.Background(), p.ID)
	require.NoError(t, err)
	assert.Equal(t, p.ID, got.ID)
	assert.Equal(t, p.OrderID, got.OrderID)
	assert.Equal(t, "i1", got.OrderItemID)
	assert.Equal(t, p.CustomerID, got.CustomerID)
	assert.Equal(t, "off-1", got.OfferingID)
	assert.Equal(t, 2, got.Quantity)
	assert.Equal(t, domain.StatusCreated, got.Status)
	assert.WithinDuration(t, t0, got.CreatedAt, time.Second)
}

func TestCreateProducts_NothingToStore(t *testing.T) {
	assert.NoError(t, repository.NewRepository(setupDB(t)).CreateProducts(context.Background(), nil))
}

// A redelivered event builds new product ids for the same order items: nothing may be stored twice.
func TestCreateProducts_IsIdempotentPerOrderItem(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	orderID, customer := uuid.NewString(), "cust-"+uuid.NewString()
	first := []domain.Product{newProduct(orderID, "i1", customer, t0), newProduct(orderID, "i2", customer, t0)}
	again := []domain.Product{newProduct(orderID, "i1", customer, t0), newProduct(orderID, "i2", customer, t0)}

	require.NoError(t, repo.CreateProducts(context.Background(), first))
	require.NoError(t, repo.CreateProducts(context.Background(), again))

	got, _, err := repo.ListProducts(context.Background(), customer, 0, 10)
	require.NoError(t, err)
	require.Len(t, got, 2)
	ids := []string{got[0].ID, got[1].ID}
	assert.ElementsMatch(t, []string{first[0].ID, first[1].ID}, ids, "the first delivery's products are kept")
}

func TestCreateProducts_AuditsTheActingUser(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	p := newProduct(uuid.NewString(), "i1", "c", t0)

	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	require.NoError(t, repo.CreateProducts(ctx, []domain.Product{p}))
	p2 := newProduct(uuid.NewString(), "i1", "c", t0)
	require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{p2}))

	var user string
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?", p.ID).Scan(&user).Error)
	assert.Equal(t, "alice", user)
	require.NoError(t, db.Raw("SELECT user_name FROM audit.logged_actions WHERE new_data->>'id' = ?", p2.ID).Scan(&user).Error)
	assert.Equal(t, "system.product-inventory", user)
}

func TestCreateProducts_Failures(t *testing.T) {
	t.Run("set_config", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "set_config")
		err := repository.NewRepository(db).CreateProducts(context.Background(), []domain.Product{newProduct(uuid.NewString(), "i", "c", t0)})
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("insert", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "products")
		err := repository.NewRepository(db).CreateProducts(context.Background(), []domain.Product{newProduct(uuid.NewString(), "i", "c", t0)})
		assert.ErrorIs(t, err, errInjected)
	})
}

func TestGetProduct(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)

	_, err := repo.GetProduct(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, domain.ErrNotFound)

	failWhen(t, db, "query", "products")
	_, err = repo.GetProduct(context.Background(), uuid.NewString())
	assert.ErrorIs(t, err, errInjected)
	assert.NotErrorIs(t, err, domain.ErrNotFound)
}

func TestListProducts_FiltersByCustomerNewestFirstAndPages(t *testing.T) {
	repo := repository.NewRepository(setupDB(t))
	mine, other := "cust-"+uuid.NewString(), "cust-"+uuid.NewString()
	order := uuid.NewString()
	old, mid, recent := newProduct(order, "a", mine, t0), newProduct(order, "b", mine, t0.Add(time.Hour)), newProduct(order, "c", mine, t0.Add(2*time.Hour))
	require.NoError(t, repo.CreateProducts(context.Background(), []domain.Product{old, recent, mid, newProduct(order, "d", other, t0)}))

	got, total, err := repo.ListProducts(context.Background(), mine, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, 3, total)
	require.Len(t, got, 3)
	assert.Equal(t, []string{recent.ID, mid.ID, old.ID}, []string{got[0].ID, got[1].ID, got[2].ID})

	got, total, err = repo.ListProducts(context.Background(), mine, 1, 1)
	require.NoError(t, err)
	assert.Equal(t, 3, total, "the total ignores paging")
	require.Len(t, got, 1)
	assert.Equal(t, mid.ID, got[0].ID)

	all, allTotal, err := repo.ListProducts(context.Background(), "", 0, 500)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, allTotal, 4)
	assert.Equal(t, len(all), allTotal)
	assert.GreaterOrEqual(t, len(all), 4, "no customer filter lists everybody's products")
}

func TestListProducts_Failure(t *testing.T) {
	db := setupDB(t)
	failWhen(t, db, "query", "products")
	_, _, err := repository.NewRepository(db).ListProducts(context.Background(), "", 0, 10)
	assert.ErrorIs(t, err, errInjected)
}

func TestListProducts_PageQueryFailure(t *testing.T) {
	db := setupDB(t)
	// The COUNT has no LIMIT clause, so only the page query fails.
	require.NoError(t, db.Callback().Query().Before("gorm:query").Register("fail:page", func(tx *gorm.DB) {
		if _, paged := tx.Statement.Clauses["LIMIT"]; paged {
			_ = tx.AddError(errInjected)
		}
	}))
	_, _, err := repository.NewRepository(db).ListProducts(context.Background(), "", 0, 10)
	assert.ErrorIs(t, err, errInjected)
	assert.Contains(t, err.Error(), "list products")
}

func TestPendingOrders_RecordListAndForget(t *testing.T) {
	db := setupDB(t)
	repo := repository.NewRepository(db)
	ctx := context.Background()
	require.NoError(t, db.Exec("DELETE FROM pending_orders").Error)
	first, second := uuid.NewString(), uuid.NewString()

	require.NoError(t, repo.AddPendingOrder(ctx, first, "saga-1", "om down"))
	require.NoError(t, repo.AddPendingOrder(ctx, second, "saga-2", "om down"))
	require.NoError(t, repo.AddPendingOrder(ctx, first, "saga-1", "still down"), "recording again refreshes the error")

	got, err := repo.ListPendingOrders(ctx, 10)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, second, got[0].OrderID, "least recently attempted first: the refreshed row moves back")
	assert.Equal(t, first, got[1].OrderID)
	assert.Equal(t, "still down", got[1].LastError)
	assert.Equal(t, "saga-1", got[1].SagaID)
	assert.False(t, got[1].CreatedAt.IsZero())
	assert.True(t, got[1].CreatedAt.Before(got[0].CreatedAt) || got[1].CreatedAt.Equal(got[0].CreatedAt), "created_at keeps the first failure")

	limited, err := repo.ListPendingOrders(ctx, 1)
	require.NoError(t, err)
	assert.Len(t, limited, 1)

	require.NoError(t, repo.DeletePendingOrder(ctx, first))
	require.NoError(t, repo.DeletePendingOrder(ctx, first), "forgetting an unknown order is a no-op")
	got, err = repo.ListPendingOrders(ctx, 10)
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, second, got[0].OrderID)
}

func TestPendingOrders_Failures(t *testing.T) {
	ctx := context.Background()
	t.Run("add", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "create", "pending_orders")
		assert.ErrorIs(t, repository.NewRepository(db).AddPendingOrder(ctx, uuid.NewString(), "s", "c"), errInjected)
	})
	t.Run("list", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "pending_orders")
		_, err := repository.NewRepository(db).ListPendingOrders(ctx, 1)
		assert.ErrorIs(t, err, errInjected)
	})
	t.Run("delete", func(t *testing.T) {
		db := setupDB(t)
		fn := func(tx *gorm.DB) { _ = tx.AddError(errInjected) }
		require.NoError(t, db.Callback().Delete().Before("gorm:delete").Register("fail:delete", fn))
		assert.ErrorIs(t, repository.NewRepository(db).DeletePendingOrder(ctx, uuid.NewString()), errInjected)
	})
}
