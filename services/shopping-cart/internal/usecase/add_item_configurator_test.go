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
	"github.com/stretchr/testify/require"
)

type fakeChecker struct {
	err   error
	lines [][]ports.ConfigurationLine
}

func (f *fakeChecker) Check(_ context.Context, lines []ports.ConfigurationLine) error {
	f.lines = append(f.lines, lines)
	return f.err
}

func configuratorCart() *domain.Cart {
	return &domain.Cart{ID: "c", Status: domain.CartStatusActive, Version: 2,
		Items: []domain.CartItem{{ID: "i1", OfferingID: "router", Quantity: 1}, {ID: "i2", OfferingID: "fiber", Quantity: 3}}}
}

func TestAddItem_ConfigurationCheck(t *testing.T) {
	ctx := context.Background()
	newUC := func(repo *MockCartRepository, chk ports.ConfigurationChecker) ports.ManageItemsUseCase {
		return usecase.NewManageItemsUseCase(repo, new(MockQualificationClient), usecase.WithExternalPricing(), usecase.WithConfigurationChecker(chk))
	}

	t.Run("a valid configuration is added; the check sees the cart's lines plus the new one", func(t *testing.T) {
		repo, chk, cart := new(MockCartRepository), &fakeChecker{}, configuratorCart()
		repo.On("Get", ctx, "c").Return(cart, nil)
		repo.On("Save", ctx, cart, mock.Anything).Return(nil)

		require.NoError(t, newUC(repo, chk).AddItem(ctx, "c", "", "new", "", 2))

		assert.Equal(t, [][]ports.ConfigurationLine{{{OfferingID: "router", Quantity: 1}, {OfferingID: "fiber", Quantity: 3}, {OfferingID: "new", Quantity: 2}}}, chk.lines)
		assert.Len(t, cart.Items, 3)
	})

	t.Run("a new cart is checked with the one line", func(t *testing.T) {
		repo, chk := new(MockCartRepository), &fakeChecker{}
		repo.On("Get", ctx, "c").Return(nil, nil)
		repo.On("Save", ctx, mock.Anything, mock.Anything).Return(nil)

		require.NoError(t, newUC(repo, chk).AddItem(ctx, "c", "", "new", "", 1))

		assert.Equal(t, [][]ports.ConfigurationLine{{{OfferingID: "new", Quantity: 1}}}, chk.lines)
	})

	t.Run("a refused configuration is permanent, carries the violations and nothing is saved", func(t *testing.T) {
		repo, cart := new(MockCartRepository), configuratorCart()
		repo.On("Get", ctx, "c").Return(cart, nil)
		invalid := &ports.ConfigurationInvalidError{Violations: []ports.ConfigurationViolation{{Code: "INCOMPATIBLE_OFFERINGS", Message: "A excludes B."}}}

		err := newUC(repo, &fakeChecker{err: invalid}).AddItem(ctx, "c", "", "new", "", 1)

		require.Error(t, err)
		assert.True(t, rabbitmq.IsPermanent(err), "the same command is refused again")
		assert.ErrorIs(t, err, ports.ErrConfigurationInvalid)
		var got *ports.ConfigurationInvalidError
		require.ErrorAs(t, err, &got)
		assert.Equal(t, "A excludes B.", got.Messages())
		repo.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
		assert.Len(t, cart.Items, 2)
	})

	t.Run("no verdict fails closed: the add fails, is retryable and nothing is saved", func(t *testing.T) {
		repo := new(MockCartRepository)
		repo.On("Get", ctx, "c").Return(configuratorCart(), nil)
		down := errors.Join(ports.ErrConfiguratorUnavailable, errors.New("connection refused"))

		err := newUC(repo, &fakeChecker{err: down}).AddItem(ctx, "c", "", "new", "", 1)

		require.ErrorIs(t, err, ports.ErrConfiguratorUnavailable)
		assert.False(t, rabbitmq.IsPermanent(err), "a down configurator may come back: bounded retry")
		repo.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("without a checker nothing is checked", func(t *testing.T) {
		repo, cart := new(MockCartRepository), configuratorCart()
		repo.On("Get", ctx, "c").Return(cart, nil)
		repo.On("Save", ctx, cart, mock.Anything).Return(nil)

		require.NoError(t, usecase.NewManageItemsUseCase(repo, new(MockQualificationClient), usecase.WithExternalPricing()).AddItem(ctx, "c", "", "new", "", 1))
	})
}
