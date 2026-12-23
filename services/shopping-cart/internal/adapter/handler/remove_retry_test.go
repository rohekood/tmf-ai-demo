package handler_test

import (
	"context"
	"errors"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/handler"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// memCartRepo keeps one cart (and the outbox events saved with it) between deliveries.
type memCartRepo struct {
	cart   *domain.Cart
	events []domain.OutboxEvent
}

func (r *memCartRepo) Get(context.Context, string) (*domain.Cart, error) {
	c := *r.cart
	c.Items = append([]domain.CartItem(nil), r.cart.Items...)
	return &c, nil
}

func (r *memCartRepo) Save(_ context.Context, c *domain.Cart, ev []domain.OutboxEvent) error {
	r.cart = c
	r.events = append(r.events, ev...)
	return nil
}

func (r *memCartRepo) WithCartLock(ctx context.Context, _ string, fn func(context.Context) error) error {
	return fn(ctx)
}

func (r *memCartRepo) GetPrice(context.Context, string) (*domain.ProductPrice, error) {
	return nil, nil
}

func (r *memCartRepo) UpsertPrice(context.Context, *domain.ProductPrice) error { return nil }

// replyRecorder is a Publisher whose first PublishToQueue fails; it records every reply.
type replyRecorder struct {
	MockPublisher
	failFirst bool
	attempts  int
	replies   []any
}

func (p *replyRecorder) PublishToQueue(_ context.Context, _, _ string, body any) error {
	p.attempts++
	if p.failFirst && p.attempts == 1 {
		return errors.New("broker down")
	}
	p.replies = append(p.replies, body)
	return nil
}

// The whole retry-after-failed-reply path, through the real handler and use case: the remove
// commits, the reply cannot be published (the delivery is retried), the redelivery finds the
// item already absent, answers success, and the cart emitted exactly one cart-updated event.
func TestHandleRemoveItem_RetryAfterFailedReply(t *testing.T) {
	repo := &memCartRepo{cart: &domain.Cart{ID: "c", Version: 1, TotalPriceAmount: 30, Items: []domain.CartItem{
		{ID: "i1", Quantity: 1, UnitAmount: 10}, {ID: "i2", Quantity: 1, UnitAmount: 20},
	}}}
	pub := &replyRecorder{failFirst: true}
	uc := usecase.NewManageItemsUseCase(repo, nil)
	h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), repo, pub)
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "reply")
	payload := []byte(`{"cartId":"c","itemId":"i1"}`)

	first := h.HandleRemoveItem(ctx, payload)
	require.EqualError(t, first, "broker down")
	assert.False(t, rabbitmq.IsPermanent(first), "a failed reply must be retried, not dead-lettered")
	assert.Len(t, repo.cart.Items, 1, "the remove committed before the reply failed")

	second := h.HandleRemoveItem(ctx, payload) // the redelivery

	require.NoError(t, second)
	assert.Equal(t, []any{map[string]string{"cartId": "c", "itemId": "i1", "status": "removed"}}, pub.replies)
	assert.Len(t, repo.events, 1, "exactly one cart-updated outbox event across both deliveries")
	assert.Equal(t, 2, repo.cart.Version)
	assert.Equal(t, 20.0, repo.cart.TotalPriceAmount)
}
