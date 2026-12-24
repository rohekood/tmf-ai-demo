package repository

import (
	"context"
	"errors"
	"github.com/stretchr/testify/assert"
	"gorm.io/gorm"
	"reflect"
	"testing"
	"tmf/services/shopping-cart/internal/core/domain"
)

func TestToDomainCart_NilCustomerID(t *testing.T) {
	dao := &CartTable{
		ID:         "cart-1",
		CustomerID: nil,
	}

	cart := toDomainCart(dao)
	assert.Equal(t, "cart-1", cart.ID)
	assert.Equal(t, "", cart.CustomerID)
}

func TestToDAOCart_NilItems(t *testing.T) {
	cart := &domain.Cart{
		ID: "cart-1",
	}

	dao := toDAOCart(cart)
	assert.Equal(t, "cart-1", dao.ID)
}

func TestOutboxTable_StatusDefaultMatchesDomainPending(t *testing.T) {
	f, ok := reflect.TypeOf(OutboxTable{}).FieldByName("Status")
	assert.True(t, ok)
	assert.Contains(t, f.Tag.Get("gorm"), "default:'"+domain.OutboxStatusPending+"'")
}

// A ctx that carries a transaction but no lock state is not a live WithCartLock transaction: the
// call fails clearly instead of panicking on a bare type assertion.
func TestWithCartLock_CtxWithoutLockStateFails(t *testing.T) {
	ctx := context.WithValue(context.Background(), cartTxKey{}, &gorm.DB{})
	err := (&postgresCartRepo{}).WithCartLock(ctx, "c", func(context.Context) error {
		t.Fatal("callback must not run")
		return nil
	})
	if !errors.Is(err, ErrStaleCartTx) {
		t.Fatalf("got %v, want ErrStaleCartTx", err)
	}
}

func TestToDomainCart_TrimsCharPaddedCurrencies(t *testing.T) {
	cart := toDomainCart(&CartTable{ID: "c", TotalPriceCurrency: "   ", Items: []CartItemTable{{ID: "i", Currency: "EU "}}})
	assert.Equal(t, "", cart.TotalPriceCurrency)
	assert.Equal(t, "EU", cart.Items[0].Currency)
}
