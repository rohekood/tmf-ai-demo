package handler_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/handler"
	"tmf/services/shopping-cart/internal/adapter/rpc"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

func newPermHandler() (*handler.CartHandler, *MockManageItemsUseCase, *MockCartRepository) {
	uc, repo := new(MockManageItemsUseCase), new(MockCartRepository)
	h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), repo, new(MockPublisher))
	return h, uc, repo
}

func TestHandleAddItem_PermanentErrors(t *testing.T) {
	ctx := context.Background()
	cases := map[string]string{
		"missing cartId":     `{"offeringId":"o","quantity":1}`,
		"missing offeringId": `{"cartId":"c","quantity":1}`,
		"zero quantity":      `{"cartId":"c","offeringId":"o","quantity":0}`,
		"negative quantity":  `{"cartId":"c","offeringId":"o","quantity":-2}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			h, uc, _ := newPermHandler()

			err := h.HandleAddItem(ctx, []byte(payload))

			assert.True(t, rabbitmq.IsPermanent(err), "got %v", err)
			uc.AssertNotCalled(t, "AddItem", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}

	t.Run("unavailable qualification session", func(t *testing.T) {
		h, uc, _ := newPermHandler()
		uc.On("AddItem", ctx, "c", "", "o", "s", 1).Return(fmt.Errorf("failed: %w", rpc.ErrSessionUnavailable))

		err := h.HandleAddItem(ctx, []byte(`{"cartId":"c","offeringId":"o","quantity":1,"qualificationSessionId":"s"}`))

		assert.True(t, rabbitmq.IsPermanent(err))
		assert.ErrorIs(t, err, rpc.ErrSessionUnavailable)
	})

	t.Run("malformed qualification reply stays retryable", func(t *testing.T) {
		h, uc, _ := newPermHandler()
		uc.On("AddItem", ctx, "c", "", "o", "s", 1).Return(fmt.Errorf("failed: %w", rpc.ErrSessionMalformed))

		err := h.HandleAddItem(ctx, []byte(`{"cartId":"c","offeringId":"o","quantity":1,"qualificationSessionId":"s"}`))

		assert.ErrorIs(t, err, rpc.ErrSessionMalformed)
		assert.False(t, rabbitmq.IsPermanent(err))
	})

	t.Run("malformed qualification reply logs a Warn naming cart, offering and session", func(t *testing.T) {
		var buf bytes.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
		t.Cleanup(func() { slog.SetDefault(prev) })
		h, uc, _ := newPermHandler()
		uc.On("AddItem", ctx, "cart-9", "", "off-9", "sess-9", 1).Return(fmt.Errorf("failed: %w", rpc.ErrSessionMalformed))

		_ = h.HandleAddItem(ctx, []byte(`{"cartId":"cart-9","offeringId":"off-9","quantity":1,"qualificationSessionId":"sess-9"}`))

		out := buf.String()
		assert.Contains(t, out, "level=WARN")
		assert.Contains(t, out, "qualification session reply malformed")
		assert.NotContains(t, out, "expired or unknown")
		for _, want := range []string{"cartId=cart-9", "offeringId=off-9", "qualificationSessionId=sess-9"} {
			assert.Contains(t, out, want)
		}
	})

	t.Run("transient use case error stays retryable", func(t *testing.T) {
		h, uc, _ := newPermHandler()
		uc.On("AddItem", ctx, "c", "", "o", "", 1).Return(errors.New("connection refused"))

		err := h.HandleAddItem(ctx, []byte(`{"cartId":"c","offeringId":"o","quantity":1}`))

		assert.Error(t, err)
		assert.False(t, rabbitmq.IsPermanent(err))
	})
}

func TestHandleRemoveItem_PermanentErrors(t *testing.T) {
	ctx := context.Background()
	for name, payload := range map[string]string{
		"missing cartId": `{"itemId":"i"}`,
		"missing itemId": `{"cartId":"c"}`,
	} {
		t.Run(name, func(t *testing.T) {
			h, uc, _ := newPermHandler()

			err := h.HandleRemoveItem(ctx, []byte(payload))

			assert.True(t, rabbitmq.IsPermanent(err), "got %v", err)
			uc.AssertNotCalled(t, "RemoveItem", mock.Anything, mock.Anything, mock.Anything)
		})
	}

	t.Run("missing replyTo is dead-lettered before the use case runs", func(t *testing.T) {
		h, uc, _ := newPermHandler()

		err := h.HandleRemoveItem(ctx, []byte(`{"cartId":"c","itemId":"i"}`))

		assert.True(t, rabbitmq.IsPermanent(err), "got %v", err)
		uc.AssertNotCalled(t, "RemoveItem", mock.Anything, mock.Anything, mock.Anything)
	})

	rctx := context.WithValue(ctx, rabbitmq.ContextKeyReplyTo, "reply")

	t.Run("transient use case error stays retryable and sends no reply", func(t *testing.T) {
		uc, pub := new(MockManageItemsUseCase), new(MockPublisher)
		h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), new(MockCartRepository), pub)
		uc.On("RemoveItem", rctx, "c", "i").Return(errors.New("could not obtain cart lock"))

		err := h.HandleRemoveItem(rctx, []byte(`{"cartId":"c","itemId":"i"}`))

		assert.Error(t, err)
		assert.False(t, rabbitmq.IsPermanent(err))
		pub.AssertNotCalled(t, "PublishToQueue", mock.Anything, mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("unknown cart replies NOT_FOUND and is acked, not dead-lettered", func(t *testing.T) {
		uc, pub := new(MockManageItemsUseCase), new(MockPublisher)
		h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), new(MockCartRepository), pub)
		uc.On("RemoveItem", rctx, "c", "i").Return(rabbitmq.Permanent(fmt.Errorf("%w: c", ports.ErrCartNotFound)))
		pub.On("PublishToQueue", rctx, "reply", "", map[string]string{"error": "cart not found", "code": "NOT_FOUND"}).Return(nil)

		err := h.HandleRemoveItem(rctx, []byte(`{"cartId":"c","itemId":"i"}`))

		assert.NoError(t, err, "the caller already got NOT_FOUND: no DLQ entry")
		pub.AssertExpectations(t)
	})

	t.Run("a failed NOT_FOUND reply is returned so the delivery retries", func(t *testing.T) {
		uc, pub := new(MockManageItemsUseCase), new(MockPublisher)
		h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), new(MockCartRepository), pub)
		uc.On("RemoveItem", rctx, "c", "i").Return(rabbitmq.Permanent(fmt.Errorf("%w: c", ports.ErrCartNotFound)))
		pub.On("PublishToQueue", rctx, "reply", "", mock.Anything).Return(errors.New("broker down"))

		err := h.HandleRemoveItem(rctx, []byte(`{"cartId":"c","itemId":"i"}`))

		assert.EqualError(t, err, "broker down")
		assert.False(t, rabbitmq.IsPermanent(err))
	})

	t.Run("a failed success reply is returned so the delivery retries", func(t *testing.T) {
		uc, pub := new(MockManageItemsUseCase), new(MockPublisher)
		h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), new(MockCartRepository), pub)
		uc.On("RemoveItem", rctx, "c", "i").Return(nil)
		pub.On("PublishToQueue", rctx, "reply", "", mock.Anything).Return(errors.New("broker down"))

		err := h.HandleRemoveItem(rctx, []byte(`{"cartId":"c","itemId":"i"}`))

		assert.EqualError(t, err, "broker down")
	})
}

func TestHandleGetCart_PermanentErrors(t *testing.T) {
	t.Run("missing cartId", func(t *testing.T) {
		h, _, repo := newPermHandler()
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "reply")

		err := h.HandleGetCart(ctx, []byte(`{}`))

		assert.True(t, rabbitmq.IsPermanent(err))
		repo.AssertNotCalled(t, "Get", mock.Anything, mock.Anything)
	})

	t.Run("missing reply destination", func(t *testing.T) {
		h, _, repo := newPermHandler()

		err := h.HandleGetCart(context.Background(), []byte(`{"cartId":"c"}`))

		assert.True(t, rabbitmq.IsPermanent(err))
		repo.AssertNotCalled(t, "Get", mock.Anything, mock.Anything)
	})

	// Deliberately NOT a NOT_FOUND envelope (unlike HandleRemoveItem): the UI stores the cartId
	// when the add is accepted, but the cart row appears only once the async add is processed,
	// so CartPage/CartBadge/Checkout read a `null` reply as an empty cart; a 404 would turn
	// that first visit into an error state.
	t.Run("unknown cart replies with a nil cart, not an error envelope", func(t *testing.T) {
		uc, repo, pub := new(MockManageItemsUseCase), new(MockCartRepository), new(MockPublisher)
		h := handler.NewCartHandler(uc, new(MockUpdatePriceUseCase), new(MockSyncCatalogUseCase), repo, pub)
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "reply")
		repo.On("Get", ctx, "c").Return((*domain.Cart)(nil), nil)
		pub.On("PublishToQueue", ctx, "reply", "", (*domain.Cart)(nil)).Return(nil)

		err := h.HandleGetCart(ctx, []byte(`{"cartId":"c"}`))

		assert.NoError(t, err)
		pub.AssertExpectations(t)
	})

	t.Run("transient database error stays retryable", func(t *testing.T) {
		h, _, repo := newPermHandler()
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "reply")
		repo.On("Get", ctx, "c").Return((*domain.Cart)(nil), errors.New("connection refused"))

		err := h.HandleGetCart(ctx, []byte(`{"cartId":"c"}`))

		assert.Error(t, err)
		assert.False(t, rabbitmq.IsPermanent(err))
	})
}
