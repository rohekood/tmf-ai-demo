package repository_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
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
	case "row": // Raw(...).Scan(...) reads rows back through the row callbacks
		err = db.Callback().Row().Before("gorm:row").Register("fail:row:"+table, fn)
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

func TestPostgresRepo_WithUser(t *testing.T) {
	t.Run("uses the consumer's user id from the context for app.current_user", func(t *testing.T) {
		db := setupDB(t)
		repo := repository.NewCartRepository(db).(interface {
			WithUser(context.Context, func(*gorm.DB) error) error
		})
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "carol")
		var got string
		err := repo.WithUser(ctx, func(tx *gorm.DB) error {
			return tx.Raw("SELECT current_setting('app.current_user')").Scan(&got).Error
		})
		require.NoError(t, err)
		assert.Equal(t, "carol", got)
	})

	t.Run("falls back to system without a user in the context", func(t *testing.T) {
		db := setupDB(t)
		repo := repository.NewCartRepository(db).(interface {
			WithUser(context.Context, func(*gorm.DB) error) error
		})
		var got string
		err := repo.WithUser(context.Background(), func(tx *gorm.DB) error {
			return tx.Raw("SELECT current_setting('app.current_user')").Scan(&got).Error
		})
		require.NoError(t, err)
		assert.Equal(t, "system.shopping-cart", got)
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
