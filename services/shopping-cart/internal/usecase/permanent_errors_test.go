package usecase_test

import (
	"context"
	"errors"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// lockFailingRepo fails to take the cart lock, as a closed pool or a cancelled context would.
type lockFailingRepo struct {
	MockCartRepository
	err error
}

func (r *lockFailingRepo) WithCartLock(context.Context, string, func(context.Context) error) error {
	return r.err
}

func TestManageItemsUseCase_PermanentErrors(t *testing.T) {
	ctx := context.Background()

	t.Run("RemoveItem on a missing cart is permanent", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		repo.On("Get", ctx, "c").Return((*domain.Cart)(nil), nil)

		err := uc.RemoveItem(ctx, "c", "i")

		assert.True(t, rabbitmq.IsPermanent(err))
	})

	t.Run("RemoveItem on a missing item is an idempotent success", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		repo.On("Get", ctx, "c").Return(&domain.Cart{ID: "c"}, nil)

		err := uc.RemoveItem(ctx, "c", "i")

		assert.NoError(t, err)
	})

	t.Run("AddItem with an offering absent from the session is permanent", func(t *testing.T) {
		qual, session := new(MockQualificationClient), new(MockQualificationSession)
		uc := usecase.NewManageItemsUseCase(new(MockCartRepository), qual)
		qual.On("GetSession", ctx, "s").Return(session, nil)
		session.On("GetOfferingPrice", "o").Return(0.0, "", false, false)

		err := uc.AddItem(ctx, "c", "", "o", "s", 1)

		assert.True(t, rabbitmq.IsPermanent(err))
	})

	t.Run("AddItem with an ineligible offering is permanent", func(t *testing.T) {
		qual, session := new(MockQualificationClient), new(MockQualificationSession)
		uc := usecase.NewManageItemsUseCase(new(MockCartRepository), qual)
		qual.On("GetSession", ctx, "s").Return(session, nil)
		session.On("GetOfferingPrice", "o").Return(1.0, "EUR", false, true)

		err := uc.AddItem(ctx, "c", "", "o", "s", 1)

		assert.True(t, rabbitmq.IsPermanent(err))
	})
}

func TestManageItemsUseCase_TransientErrorsStayRetryable(t *testing.T) {
	ctx := context.Background()
	dbErr := errors.New("connection refused")

	t.Run("RemoveItem cart load failure", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		repo.On("Get", ctx, "c").Return(nil, dbErr)

		err := uc.RemoveItem(ctx, "c", "i")

		assert.ErrorIs(t, err, dbErr)
		assert.False(t, rabbitmq.IsPermanent(err))
	})

	t.Run("RemoveItem save failure", func(t *testing.T) {
		repo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))
		repo.On("Get", ctx, "c").Return(&domain.Cart{ID: "c", Items: []domain.CartItem{{ID: "i"}}}, nil)
		repo.On("Save", ctx, mock.Anything, mock.Anything).Return(dbErr)

		err := uc.RemoveItem(ctx, "c", "i")

		assert.ErrorIs(t, err, dbErr)
		assert.False(t, rabbitmq.IsPermanent(err))
	})

	t.Run("RemoveItem cart lock failure", func(t *testing.T) {
		uc := usecase.NewManageItemsUseCase(&lockFailingRepo{err: dbErr}, new(MockQualificationClient))

		err := uc.RemoveItem(ctx, "c", "i")

		assert.ErrorIs(t, err, dbErr)
		assert.False(t, rabbitmq.IsPermanent(err))
	})

	t.Run("AddItem cart lock failure", func(t *testing.T) {
		repo := &lockFailingRepo{err: dbErr}
		repo.On("GetPrice", ctx, "o").Return(&domain.ProductPrice{UnitAmount: 1, Currency: "EUR"}, nil)
		uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))

		err := uc.AddItem(ctx, "c", "", "o", "", 1)

		assert.ErrorIs(t, err, dbErr)
		assert.False(t, rabbitmq.IsPermanent(err))
	})

	t.Run("AddItem session lookup transport failure", func(t *testing.T) {
		qual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(new(MockCartRepository), qual)
		qual.On("GetSession", ctx, "s").Return(nil, dbErr)

		err := uc.AddItem(ctx, "c", "", "o", "s", 1)

		assert.ErrorIs(t, err, dbErr)
		assert.False(t, rabbitmq.IsPermanent(err))
	})
}
