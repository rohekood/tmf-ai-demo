package repository

import (
	"github.com/stretchr/testify/assert"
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
