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
	err     error
	errAt   map[int]error // by 0-based call number, overrides err
	onCheck func()
	lines   [][]ports.ConfigurationLine
}

func (f *fakeChecker) Check(_ context.Context, lines []ports.ConfigurationLine) error {
	if f.onCheck != nil {
		f.onCheck()
	}
	n := len(f.lines)
	f.lines = append(f.lines, lines)
	if err, ok := f.errAt[n]; ok {
		return err
	}
	return f.err
}

// lockSpyRepo flags the span of WithCartLock.
type lockSpyRepo struct {
	*MockCartRepository
	inLock *bool
}

func (r *lockSpyRepo) WithCartLock(ctx context.Context, id string, fn func(context.Context) error) error {
	*r.inLock = true
	defer func() { *r.inLock = false }()
	return r.MockCartRepository.WithCartLock(ctx, id, fn)
}

func configuratorCart() *domain.Cart {
	return &domain.Cart{ID: "c", Status: domain.CartStatusActive, Version: 2,
		Items: []domain.CartItem{{ID: "i1", OfferingID: "router", Quantity: 1}, {ID: "i2", OfferingID: "fiber", Quantity: 3}}}
}

func TestAddItem_ConfigurationCheck(t *testing.T) {
	ctx := context.Background()
	newUC := func(repo ports.CartRepository, chk ports.ConfigurationChecker) ports.ManageItemsUseCase {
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

	t.Run("the check runs before the cart lock, the lock only re-checks a changed cart", func(t *testing.T) {
		repo, chk, cart := new(MockCartRepository), &fakeChecker{}, configuratorCart()
		inLock := false
		chk.onCheck = func() { assert.False(t, inLock, "HTTP call inside the lock") }
		repo.On("Get", ctx, "c").Return(cart, nil)
		repo.On("Save", ctx, cart, mock.Anything).Return(nil)

		require.NoError(t, newUC(&lockSpyRepo{MockCartRepository: repo, inLock: &inLock}, chk).AddItem(ctx, "c", "", "new", "", 2))

		assert.Len(t, chk.lines, 1, "unchanged cart: one check, none under the lock")
	})

	t.Run("a cart changed between the check and the lock is checked again under the lock", func(t *testing.T) {
		repo, chk := new(MockCartRepository), &fakeChecker{}
		first, second := configuratorCart(), configuratorCart()
		second.Items = append(second.Items, domain.CartItem{ID: "i3", OfferingID: "extra", Quantity: 1})
		repo.On("Get", ctx, "c").Return(first, nil).Once()
		repo.On("Get", ctx, "c").Return(second, nil).Once()
		repo.On("Save", ctx, second, mock.Anything).Return(nil)

		require.NoError(t, newUC(repo, chk).AddItem(ctx, "c", "", "new", "", 1))

		require.Len(t, chk.lines, 2)
		assert.Len(t, chk.lines[0], 3)
		assert.Len(t, chk.lines[1], 4)
	})

	t.Run("a change that makes the configuration invalid is refused under the lock", func(t *testing.T) {
		repo := new(MockCartRepository)
		chk := &fakeChecker{errAt: map[int]error{1: &ports.ConfigurationInvalidError{}}}
		changed := configuratorCart()
		changed.Items = changed.Items[:1]
		repo.On("Get", ctx, "c").Return(configuratorCart(), nil).Once()
		repo.On("Get", ctx, "c").Return(changed, nil).Once()

		err := newUC(repo, chk).AddItem(ctx, "c", "", "new", "", 1)

		assert.True(t, rabbitmq.IsPermanent(err))
		repo.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("the re-check under the lock still makes the HTTP call inside the lock; a no-verdict there is retryable (requeues the command) and nothing is saved", func(t *testing.T) {
		repo, chk := new(MockCartRepository), &fakeChecker{}
		inLock, checkedInLock := false, []bool{}
		chk.onCheck = func() { checkedInLock = append(checkedInLock, inLock) }
		chk.errAt = map[int]error{1: errors.Join(ports.ErrConfiguratorUnavailable, errors.New("timeout"))}
		changed := configuratorCart()
		changed.Items = changed.Items[:1]
		repo.On("Get", ctx, "c").Return(configuratorCart(), nil).Once()
		repo.On("Get", ctx, "c").Return(changed, nil).Once()

		err := newUC(&lockSpyRepo{MockCartRepository: repo, inLock: &inLock}, chk).AddItem(ctx, "c", "", "new", "", 1)

		assert.Equal(t, []bool{false, true}, checkedInLock, "the second check is an HTTP call under the lock (bounded by the breaker)")
		require.ErrorIs(t, err, ports.ErrConfiguratorUnavailable)
		assert.False(t, rabbitmq.IsPermanent(err), "retryable: the consumer requeues the command")
		repo.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("a failing snapshot read fails the add before any check", func(t *testing.T) {
		repo, chk := new(MockCartRepository), &fakeChecker{}
		repo.On("Get", ctx, "c").Return(nil, errors.New("db down"))

		require.Error(t, newUC(repo, chk).AddItem(ctx, "c", "", "new", "", 1))
		assert.Empty(t, chk.lines)
	})
}
