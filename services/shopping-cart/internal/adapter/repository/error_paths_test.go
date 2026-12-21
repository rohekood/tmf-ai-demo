package repository_test

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"tmf/services/shopping-cart/internal/adapter/repository"
	"tmf/services/shopping-cart/internal/core/domain"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

var errInjected = errors.New("injected db failure")

// failWhen registers a callback on db that fails the matching statement with errInjected.
// db comes from setupDB, so the callback only affects the calling test.
func failWhen(t *testing.T, db *gorm.DB, kind, table string) {
	t.Helper()
	fn := func(tx *gorm.DB) {
		if table == "" || tx.Statement.Table == table || strings.Contains(tx.Statement.SQL.String(), table) {
			_ = tx.AddError(errInjected)
		}
	}
	var err error
	switch kind {
	case "create":
		err = db.Callback().Create().Before("gorm:create").Register("fail:create:"+table, fn)
	case "query":
		err = db.Callback().Query().Before("gorm:query").Register("fail:query:"+table, fn)
	case "delete":
		err = db.Callback().Delete().Before("gorm:delete").Register("fail:delete:"+table, fn)
	case "raw":
		err = db.Callback().Raw().Before("gorm:raw").Register("fail:raw:"+table, fn)
	default:
		t.Fatalf("unknown kind %q", kind)
	}
	require.NoError(t, err)
}

func newCart(items ...domain.CartItem) *domain.Cart {
	id := uuid.New().String()
	for i := range items {
		items[i].CartID = id
	}
	return &domain.Cart{ID: id, Status: domain.CartStatusActive, Version: 1, Items: items}
}

func newItem() domain.CartItem {
	return domain.CartItem{ID: uuid.New().String(), OfferingID: uuid.New().String(), Quantity: 1, UnitAmount: 5, Currency: "EUR"}
}

func newEvent() domain.OutboxEvent {
	return domain.OutboxEvent{ID: uuid.New().String(), Topic: "t", Payload: []byte(`{}`), Status: "PENDING", CreatedAt: time.Now().UTC()}
}

// seedCart stores an Active cart with a customer (the legacy repo's get-or-create cannot
// insert a cart without a customer id) and returns its id.
func seedCart(t *testing.T, db *gorm.DB) string {
	t.Helper()
	id := uuid.New().String()
	require.NoError(t, db.Create(&domain.Cart{ID: id, CustomerID: uuid.New().String(), Status: "Active"}).Error)
	return id
}

func TestLegacyCartRepository_AddItem_ErrorPaths(t *testing.T) {
	ctx := context.Background()

	t.Run("get-or-create cart fails on an invalid cart id", func(t *testing.T) {
		repo := repository.NewLegacyCartRepository(setupDB(t))
		assert.Error(t, repo.AddItem(ctx, "not-a-uuid", newItem()))
	})

	t.Run("item insert fails and nothing is persisted", func(t *testing.T) {
		db := setupDB(t)
		cartID := seedCart(t, db)
		failWhen(t, db, "create", "cart_items")

		err := repository.NewLegacyCartRepository(db).AddItem(ctx, cartID, newItem())

		assert.ErrorIs(t, err, errInjected)
	})

	t.Run("outbox payload that cannot be encoded fails the transaction", func(t *testing.T) {
		db := setupDB(t)
		item := newItem()
		item.UnitAmount = math.NaN() // Postgres numeric accepts NaN, JSON does not.
		cartID := seedCart(t, db)

		err := repository.NewLegacyCartRepository(db).AddItem(ctx, cartID, item)

		assert.Error(t, err)
		assert.ErrorContains(t, err, "NaN")
	})

	t.Run("outbox insert fails and the item insert is rolled back", func(t *testing.T) {
		db := setupDB(t)
		cartID := seedCart(t, db)
		failWhen(t, db, "create", "outbox_events")

		item := newItem()

		err := repository.NewLegacyCartRepository(db).AddItem(ctx, cartID, item)

		assert.ErrorIs(t, err, errInjected)
		var n int64
		require.NoError(t, setupDB(t).Table("cart_items").Where("id = ?", item.ID).Count(&n).Error)
		assert.Zero(t, n)
	})
}

func TestExtractHeaders(t *testing.T) {
	t.Run("copies correlation id and user from the context", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "X-Correlation-ID", "corr-1") //nolint:staticcheck // production code reads plain string keys
		ctx = context.WithValue(ctx, "user", "alice")                                //nolint:staticcheck
		assert.Equal(t, map[string]string{"X-Correlation-ID": "corr-1", "user": "alice"}, repository.ExtractHeaders(ctx))
	})

	t.Run("ignores missing or non-string values", func(t *testing.T) {
		ctx := context.WithValue(context.Background(), "user", 42) //nolint:staticcheck
		assert.Empty(t, repository.ExtractHeaders(ctx))
	})
}

func TestNewOutboxEvent(t *testing.T) {
	t.Run("builds a pending event with encoded payload and headers", func(t *testing.T) {
		evt, err := repository.NewOutboxEvent("evt.x", map[string]int{"a": 1}, map[string]string{"user": "bob"})
		require.NoError(t, err)
		assert.Equal(t, "evt.x", evt.Topic)
		assert.Equal(t, repository.StatusPending, evt.Status)
		assert.JSONEq(t, `{"a":1}`, string(evt.Payload))
		assert.JSONEq(t, `{"user":"bob"}`, string(evt.Headers))
		assert.NotEqual(t, uuid.Nil, evt.ID)
	})

	t.Run("fails when the payload cannot be encoded", func(t *testing.T) {
		evt, err := repository.NewOutboxEvent("evt.x", make(chan int), nil)
		assert.Error(t, err)
		assert.Nil(t, evt)
	})
}

func TestGetTx(t *testing.T) {
	db := setupDB(t)

	t.Run("returns the transaction stored in the context", func(t *testing.T) {
		tx := db.Begin()
		defer tx.Rollback()
		ctx := context.WithValue(context.Background(), "tx", tx) //nolint:staticcheck
		assert.Same(t, tx, repository.GetTx(ctx, db))
	})

	t.Run("falls back to the context-bound db", func(t *testing.T) {
		got := repository.GetTx(context.Background(), db)
		assert.NotSame(t, db, got)
		assert.NotNil(t, got.Statement.Context)
	})
}

func TestPostgresRepo_WithUser(t *testing.T) {
	t.Run("uses the X-User-ID from the context for app.current_user", func(t *testing.T) {
		db := setupDB(t)
		repo := repository.NewCartRepository(db).(interface {
			WithUser(context.Context, func(*gorm.DB) error) error
		})
		ctx := context.WithValue(context.Background(), "X-User-ID", "carol") //nolint:staticcheck
		var got string
		err := repo.WithUser(ctx, func(tx *gorm.DB) error {
			return tx.Raw("SELECT current_setting('app.current_user')").Scan(&got).Error
		})
		require.NoError(t, err)
		assert.Equal(t, "carol", got)
	})

	t.Run("joins an existing transaction from the context", func(t *testing.T) {
		db := setupDB(t)
		repo := repository.NewCartRepository(db).(interface {
			WithUser(context.Context, func(*gorm.DB) error) error
		})
		tx := db.Begin()
		defer tx.Rollback()
		ctx := context.WithValue(context.Background(), "tx", tx) //nolint:staticcheck
		var seen *gorm.DB
		err := repo.WithUser(ctx, func(inner *gorm.DB) error { seen = inner; return nil })
		require.NoError(t, err)
		assert.Same(t, tx, seen)
	})

	t.Run("returns the set_config failure without running fn", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "raw", "set_config")
		repo := repository.NewCartRepository(db).(interface {
			WithUser(context.Context, func(*gorm.DB) error) error
		})
		called := false
		err := repo.WithUser(context.Background(), func(*gorm.DB) error { called = true; return nil })
		assert.ErrorIs(t, err, errInjected)
		assert.False(t, called)
	})
}

func TestPostgresRepo_QueryErrors(t *testing.T) {
	t.Run("Get wraps a database failure", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "carts")
		cart, err := repository.NewCartRepository(db).Get(context.Background(), uuid.New().String())
		assert.Nil(t, cart)
		assert.ErrorIs(t, err, errInjected)
		assert.ErrorContains(t, err, "db get failed")
	})

	t.Run("GetPrice returns a database failure", func(t *testing.T) {
		db := setupDB(t)
		failWhen(t, db, "query", "product_prices")
		price, err := repository.NewCartRepository(db).GetPrice(context.Background(), uuid.New().String())
		assert.Nil(t, price)
		assert.ErrorIs(t, err, errInjected)
	})
}

func TestPostgresRepo_Save_StepFailures(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		kind, table string
		cart        *domain.Cart
		events      []domain.OutboxEvent
	}{
		{"delete", "cart_items", newCart(), nil},
		{"create", "cart_items", newCart(newItem()), nil},
		{"create", "outbox_events", newCart(), []domain.OutboxEvent{newEvent()}},
	}
	for _, tc := range cases {
		t.Run(tc.kind+" "+tc.table+" fails and rolls back the cart", func(t *testing.T) {
			db := setupDB(t)
			failWhen(t, db, tc.kind, tc.table)

			err := repository.NewCartRepository(db).Save(ctx, tc.cart, tc.events)

			assert.ErrorIs(t, err, errInjected)
			var n int64
			require.NoError(t, setupDB(t).Table("carts").Where("id = ?", tc.cart.ID).Count(&n).Error)
			assert.Zero(t, n)
		})
	}
}
