package handler_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/handler"
	"tmf/services/shopping-cart/internal/adapter/rpc"
	"tmf/services/shopping-cart/internal/core/domain"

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
			uc.AssertNotCalled(t, "AddItem", mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything)
		})
	}

	t.Run("unavailable qualification session", func(t *testing.T) {
		h, uc, _ := newPermHandler()
		uc.On("AddItem", ctx, "c", "o", "s", 1).Return(fmt.Errorf("failed: %w", rpc.ErrSessionUnavailable))

		err := h.HandleAddItem(ctx, []byte(`{"cartId":"c","offeringId":"o","quantity":1,"qualificationSessionId":"s"}`))

		assert.True(t, rabbitmq.IsPermanent(err))
		assert.ErrorIs(t, err, rpc.ErrSessionUnavailable)
	})

	t.Run("malformed qualification reply stays retryable", func(t *testing.T) {
		h, uc, _ := newPermHandler()
		uc.On("AddItem", ctx, "c", "o", "s", 1).Return(fmt.Errorf("failed: %w", rpc.ErrSessionMalformed))

		err := h.HandleAddItem(ctx, []byte(`{"cartId":"c","offeringId":"o","quantity":1,"qualificationSessionId":"s"}`))

		assert.ErrorIs(t, err, rpc.ErrSessionMalformed)
		assert.False(t, rabbitmq.IsPermanent(err))
	})

	t.Run("transient use case error stays retryable", func(t *testing.T) {
		h, uc, _ := newPermHandler()
		uc.On("AddItem", ctx, "c", "o", "", 1).Return(errors.New("connection refused"))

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

	t.Run("transient use case error stays retryable", func(t *testing.T) {
		h, uc, _ := newPermHandler()
		uc.On("RemoveItem", ctx, "c", "i").Return(errors.New("could not obtain cart lock"))

		err := h.HandleRemoveItem(ctx, []byte(`{"cartId":"c","itemId":"i"}`))

		assert.Error(t, err)
		assert.False(t, rabbitmq.IsPermanent(err))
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

	t.Run("transient database error stays retryable", func(t *testing.T) {
		h, _, repo := newPermHandler()
		ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "reply")
		repo.On("Get", ctx, "c").Return((*domain.Cart)(nil), errors.New("connection refused"))

		err := h.HandleGetCart(ctx, []byte(`{"cartId":"c"}`))

		assert.Error(t, err)
		assert.False(t, rabbitmq.IsPermanent(err))
	})
}
