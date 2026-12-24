package usecase_test

import (
	"context"
	"errors"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// An offering whose price the cart has not synced yet must not be added at unit price 0 (a silent
// free cart): the add fails with a retryable error so the catalog sync can land first.
func TestAddItem_NoSyncedPrice(t *testing.T) {
	ctx := context.Background()

	t.Run("not synced is a retryable error and saves nothing", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		repo.On("GetPrice", ctx, "o").Return(nil, nil)

		err := uc.AddItem(ctx, "c", "", "o", "", 1)

		assert.ErrorIs(t, err, ports.ErrPriceNotSynced)
		assert.False(t, rabbitmq.IsPermanent(err), "the sync may still be in flight: retry")
		repo.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("a price lookup failure fails the add instead of pricing at 0", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		dbErr := errors.New("db down")
		repo.On("GetPrice", ctx, "o").Return(nil, dbErr)

		err := uc.AddItem(ctx, "c", "", "o", "", 1)

		assert.ErrorIs(t, err, dbErr)
		assert.False(t, rabbitmq.IsPermanent(err))
		repo.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("a synced price of 0 is a free offering and is added", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		repo.On("GetPrice", ctx, "o").Return(&domain.ProductPrice{UnitAmount: 0, Currency: "EUR"}, nil)
		repo.On("Get", ctx, "c").Return(nil, nil)
		repo.On("Save", ctx, mock.MatchedBy(func(c *domain.Cart) bool {
			return len(c.Items) == 1 && c.Items[0].UnitAmount == 0 && c.TotalPriceAmount == 0
		}), mock.Anything).Return(nil)

		assert.NoError(t, uc.AddItem(ctx, "c", "", "o", "", 1))
		repo.AssertExpectations(t)
	})
}

// A cart read failure after the price resolved is returned, not swallowed.
func TestAddItem_CartLoadFailure(t *testing.T) {
	ctx := context.Background()
	repo := new(MockCartRepository)
	uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
	dbErr := errors.New("db down")
	repo.On("GetPrice", ctx, "o").Return(&domain.ProductPrice{UnitAmount: 1, Currency: "EUR"}, nil)
	repo.On("Get", ctx, "c").Return((*domain.Cart)(nil), dbErr)

	assert.ErrorIs(t, uc.AddItem(ctx, "c", "", "o", "", 1), dbErr)
}
