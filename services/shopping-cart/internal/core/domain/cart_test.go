package domain_test

import (
	"encoding/json"
	"os/exec"
	"reflect"
	"strings"
	"testing"

	"tmf/services/shopping-cart/internal/core/domain"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCartItem_MarshalJSON(t *testing.T) {
	item := domain.CartItem{
		ID:         "item-1",
		CartID:     "cart-1",
		OfferingID: "off-1",
		Quantity:   2,
		UnitAmount: 100.50,
		Currency:   "EUR",
	}

	b, err := json.Marshal(item)
	assert.NoError(t, err)

	var result map[string]any
	err = json.Unmarshal(b, &result)
	assert.NoError(t, err)

	assert.Equal(t, "item-1", result["id"])
	assert.Equal(t, float64(2), result["quantity"])

	priceMap, ok := result["price"].(map[string]any)
	assert.True(t, ok)
	assert.Equal(t, 100.50, priceMap["amount"])
	assert.Equal(t, "EUR", priceMap["currency"])
}

// The domain must stay free of persistence and messaging frameworks
// (docs/ARCHITECTURE.md s.2.2, docs/architecture/POSTGRES_STANDARDS.md s.2).
func TestDomainPackageHasNoInfrastructureDependencies(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "tmf/services/shopping-cart/internal/core/domain").CombinedOutput()
	require.NoError(t, err, string(out))
	for _, dep := range strings.Fields(string(out)) {
		for _, banned := range []string{"gorm.io", "amqp", "github.com/gin-gonic"} {
			assert.NotContains(t, dep, banned, "domain must not depend on %s", dep)
		}
	}
}

func TestDomainHasNoGormTags(t *testing.T) {
	for _, typ := range []reflect.Type{
		reflect.TypeOf(domain.Cart{}), reflect.TypeOf(domain.CartItem{}),
		reflect.TypeOf(domain.ProductPrice{}), reflect.TypeOf(domain.OutboxEvent{}),
		reflect.TypeOf(domain.CartUpdatedEvent{}),
	} {
		for i := 0; i < typ.NumField(); i++ {
			assert.Empty(t, typ.Field(i).Tag.Get("gorm"), "%s.%s", typ.Name(), typ.Field(i).Name)
		}
	}
}
