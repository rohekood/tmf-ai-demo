package repository_test

import (
	"context"
	"fmt"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/adapter/handler"
	"tmf/services/pricing/internal/adapter/repository"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/usecase"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The scenarios below run the real PricingHandler and real use cases against the real
// repository and Postgres, so the handler's choice of ordering timestamp and the repository's
// conditional upsert are tested together (the handler tests use an in-memory replica fake, the
// repository tests hand-built timestamps).

func newScenario(t *testing.T) (*handler.PricingHandler, string, func() (amount float64, active bool)) {
	t.Helper()
	db := setupDB(t)
	repo := repository.NewRepository(db)
	repricing := usecase.NewRepriceUseCase(repo, domain.FlatTax(0))
	h := handler.NewPricingHandler(usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)), usecase.NewSyncCatalogUseCase(repo, repricing), usecase.NewSyncCustomerUseCase(repo, repricing), usecase.NewSyncCampaignUseCase(repo))
	id := uuid.NewString()
	current := func() (float64, bool) {
		prices, err := repo.GetPrices(context.Background(), []string{id})
		require.NoError(t, err)
		p, ok := prices[id]
		return p.Amount, ok
	}
	return h, id, current
}

func offeringUpdated(t *testing.T, h *handler.PricingHandler, id string, value float64, lastUpdate string) {
	t.Helper()
	p := fmt.Sprintf(`{"productOffering":{"id":%q,"lastUpdate":%q,"productOfferingPrice":[{"priceType":"recurring","price":{"unit":"EUR","value":%v}}]}}`, id, lastUpdate, value)
	require.NoError(t, h.HandleCatalogEvent(context.Background(), []byte(p)))
}

func offeringDeleted(t *testing.T, h *handler.PricingHandler, id, deletedAt string) {
	t.Helper()
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")
	require.NoError(t, h.HandleCatalogEvent(ctx, []byte(fmt.Sprintf(`{"id":%q,"deletedAt":%q}`, id, deletedAt))))
}

// A delete, then a newer update (the offering was re-priced): the price is back at the new value.
func TestHandlerToRepository_DeleteThenNewerUpdateReactivatesThePrice(t *testing.T) {
	h, id, current := newScenario(t)
	offeringUpdated(t, h, id, 10, "2026-12-01T10:00:00Z")
	offeringDeleted(t, h, id, "2026-12-01T11:00:00Z")
	_, active := current()
	assert.False(t, active, "the delete removes the price from pricing")

	offeringUpdated(t, h, id, 12.5, "2026-12-01T12:00:00Z")
	amount, active := current()
	assert.True(t, active)
	assert.Equal(t, 12.5, amount)
}

// A delete redelivered after the offering was re-created is older than the re-create: it must not
// kill the new price, and a redelivered old update must not bring back the old one either.
func TestHandlerToRepository_RedeliveredDeleteAfterRecreateDoesNotWin(t *testing.T) {
	h, id, current := newScenario(t)
	offeringUpdated(t, h, id, 10, "2026-12-01T10:00:00Z")
	offeringDeleted(t, h, id, "2026-12-01T11:00:00Z")
	offeringUpdated(t, h, id, 12.5, "2026-12-01T12:00:00Z") // re-created

	offeringDeleted(t, h, id, "2026-12-01T11:00:00Z") // the same delete, redelivered
	amount, active := current()
	assert.True(t, active, "a redelivered delete must not deactivate the re-created offering")
	assert.Equal(t, 12.5, amount)

	offeringUpdated(t, h, id, 10, "2026-12-01T10:00:00Z") // the first update, redelivered
	amount, _ = current()
	assert.Equal(t, 12.5, amount, "a redelivered old update must not overwrite the newer price")
}

// The old receipt-time fallback is gone: a delete without deletedAt is dead-lettered and the
// replica keeps its price.
func TestHandlerToRepository_DeleteWithoutDeletedAtIsDeadLetteredAndChangesNothing(t *testing.T) {
	h, id, current := newScenario(t)
	offeringUpdated(t, h, id, 10, "2026-12-01T10:00:00Z")
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyRoutingKey, "evt.catalog.offering.deleted")
	err := h.HandleCatalogEvent(ctx, []byte(fmt.Sprintf(`{"id":%q}`, id)))
	require.Error(t, err)
	assert.True(t, rabbitmq.IsPermanent(err))
	amount, active := current()
	assert.True(t, active)
	assert.Equal(t, 10.0, amount)
}

// A cart that arrives before its customer and its offering is replicated is priced once the
// last missing row arrives: real handler, use cases and Postgres, answer read from the outbox.
func TestHandlerToRepository_CartLeftInPricingIsPricedWhenTheReplicaRowsArrive(t *testing.T) {
	db := setupDB(t)
	cart, customer, offering := uuid.NewString(), uuid.NewString(), uuid.NewString()
	repo := repository.NewRepository(db)
	repricing := usecase.NewRepriceUseCase(repo, domain.FlatTax(0))
	h := handler.NewPricingHandler(usecase.NewPriceCartUseCase(repo, domain.FlatTax(0)), usecase.NewSyncCatalogUseCase(repo, repricing), usecase.NewSyncCustomerUseCase(repo, repricing), usecase.NewSyncCampaignUseCase(repo))
	answers := func() int64 {
		var n int64
		require.NoError(t, db.Table("outbox_events").Where("payload->>'cartId' = ?", cart).Count(&n).Error)
		return n
	}
	ctx := context.Background()

	cartEvent := fmt.Sprintf(`{"id":%q,"customerId":%q,"version":3,"items":[{"id":%q,"offeringId":%q,"quantity":1}]}`, cart, customer, uuid.NewString(), offering)
	require.NoError(t, h.HandleCartUpdated(ctx, []byte(cartEvent)))
	assert.Zero(t, answers())

	offeringUpdated(t, h, offering, 10, "2026-12-01T10:00:00Z")
	assert.Zero(t, answers(), "the customer is still missing")

	require.NoError(t, h.HandleCustomerEvent(ctx, []byte(fmt.Sprintf(`{"id":%q,"characteristics":[{"name":"tier","value":"VIP"}]}`, customer))))
	assert.EqualValues(t, 1, answers())
	var pending int64
	require.NoError(t, db.Table("pending_carts").Where("cart_id = ?", cart).Count(&pending).Error)
	assert.Zero(t, pending, "a priced cart is no longer pending")
}
