package usecase_test

import (
	"context"
	"errors"
	"math"
	"testing"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"
	"tmf/services/shopping-cart/internal/usecase"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
)

// MockCartRepository is a mock implementation of ports.CartRepository
type MockCartRepository struct {
	mock.Mock
}

func (m *MockCartRepository) Get(ctx context.Context, id string) (*domain.Cart, error) {
	args := m.Called(ctx, id)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*domain.Cart), args.Error(1)
}

func (m *MockCartRepository) Save(ctx context.Context, cart *domain.Cart, events []domain.OutboxEvent) error {
	args := m.Called(ctx, cart, events)
	return args.Error(0)
}

// WithCartLock is a passthrough: the tests assert the Get/Save calls, the lock is covered by
// the real-DB test in the repository package.
func (m *MockCartRepository) WithCartLock(ctx context.Context, cartID string, fn func(ctx context.Context) error) error {
	return fn(ctx)
}

func (m *MockCartRepository) GetPrice(ctx context.Context, offeringID string) (*domain.ProductPrice, error) {
	args := m.Called(ctx, offeringID)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(*domain.ProductPrice), args.Error(1)
}

func (m *MockCartRepository) UpsertPrice(ctx context.Context, price *domain.ProductPrice) error {
	args := m.Called(ctx, price)
	return args.Error(0)
}

// MockQualificationClient for testing
type MockQualificationClient struct {
	mock.Mock
}

// MockQualificationSession for testing
type MockQualificationSession struct {
	mock.Mock
}

func (m *MockQualificationSession) GetOfferingPrice(offeringID string) (price float64, currency string, eligible bool, found bool) {
	args := m.Called(offeringID)
	return args.Get(0).(float64), args.String(1), args.Bool(2), args.Bool(3)
}

func (m *MockQualificationClient) GetSession(ctx context.Context, sessionID string) (usecase.QualificationSession, error) {
	args := m.Called(ctx, sessionID)
	if args.Get(0) == nil {
		return nil, args.Error(1)
	}
	return args.Get(0).(usecase.QualificationSession), args.Error(1)
}

func TestManageItemsUseCase_RemoveItem(t *testing.T) {
	ctx := context.Background()

	t.Run("Should remove item successfully", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		mockQual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQual)

		existingItem := domain.CartItem{ID: "item-1", OfferingID: "offering-abc", Quantity: 1, UnitAmount: 10.0, Currency: "EUR"}
		existingCart := &domain.Cart{
			ID:      "cart-1",
			Status:  domain.CartStatusActive,
			Version: 3,
			Items:   []domain.CartItem{existingItem},
		}

		mockRepo.On("Get", ctx, "cart-1").Return(existingCart, nil)
		mockRepo.On("Save", ctx, mock.MatchedBy(func(c *domain.Cart) bool {
			return c.ID == "cart-1" &&
				c.Version == 4 &&
				len(c.Items) == 0 &&
				c.TotalPriceAmount == 0
		}), mock.MatchedBy(func(events []domain.OutboxEvent) bool {
			return len(events) == 1 && events[0].Status == "PENDING"
		})).Return(nil)

		err := uc.RemoveItem(ctx, "cart-1", "item-1")

		assert.NoError(t, err)
		mockRepo.AssertExpectations(t)
	})

	t.Run("Should return error when cart not found", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		mockQual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQual)

		mockRepo.On("Get", ctx, "cart-missing").Return((*domain.Cart)(nil), nil)

		err := uc.RemoveItem(ctx, "cart-missing", "item-1")

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "not found")
		assert.ErrorIs(t, err, ports.ErrCartNotFound)
	})

	t.Run("Should succeed without saving when item not found in cart", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		mockQual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQual)

		existingCart := &domain.Cart{
			ID:      "cart-1",
			Status:  domain.CartStatusActive,
			Version: 1,
			Items:   []domain.CartItem{{ID: "item-other", OfferingID: "offering-1", Quantity: 1}},
		}

		mockRepo.On("Get", ctx, "cart-1").Return(existingCart, nil)

		err := uc.RemoveItem(ctx, "cart-1", "item-not-here")

		assert.NoError(t, err)
		mockRepo.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
		assert.Equal(t, 1, existingCart.Version)
		assert.Len(t, existingCart.Items, 1)
	})

	t.Run("Should return error when repo Get fails", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		mockQual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQual)

		mockRepo.On("Get", ctx, "cart-1").Return((*domain.Cart)(nil), errors.New("db error"))

		err := uc.RemoveItem(ctx, "cart-1", "item-1")

		assert.Error(t, err)
	})

	t.Run("Should return error when repo Save fails", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		mockQual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQual)

		existingCart := &domain.Cart{
			ID:      "cart-1",
			Status:  domain.CartStatusActive,
			Version: 1,
			Items:   []domain.CartItem{{ID: "item-1", OfferingID: "offering-1", Quantity: 1}},
		}

		mockRepo.On("Get", ctx, "cart-1").Return(existingCart, nil)
		mockRepo.On("Save", ctx, mock.Anything, mock.Anything).Return(errors.New("save failed"))

		err := uc.RemoveItem(ctx, "cart-1", "item-1")

		assert.Error(t, err)
	})
}

func TestManageItemsUseCase_AddItem(t *testing.T) {
	ctx := context.Background()

	t.Run("Scenario 1: New Cart", func(t *testing.T) {
		// Arrange
		mockRepo := new(MockCartRepository)
		mockQualClient := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQualClient)
		cartID := "cart-123"
		offeringID := "offering-abc"
		qty := 2

		// Expect Get to return nil (cart not found)
		mockRepo.On("Get", ctx, cartID).Return(nil, nil)

		// Expect GetPrice
		mockRepo.On("GetPrice", ctx, offeringID).Return(&domain.ProductPrice{UnitAmount: 10.0, Currency: "EUR"}, nil)

		// Expect Save to be called with a new cart
		mockRepo.On("Save", ctx, mock.MatchedBy(func(c *domain.Cart) bool {
			return c.ID == cartID &&
				c.Version == 2 && // 1 (init) + 1 (increment)
				c.Status == domain.CartStatusActive &&
				len(c.Items) == 1 &&
				c.Items[0].OfferingID == offeringID &&
				c.Items[0].Quantity == qty
		}), mock.MatchedBy(func(events []domain.OutboxEvent) bool {
			return len(events) == 1 && events[0].Status == "PENDING"
		})).Return(nil)

		// Act
		err := uc.AddItem(ctx, cartID, offeringID, "", qty)

		// Assert
		assert.NoError(t, err)
		mockRepo.AssertExpectations(t)
	})

	t.Run("Scenario 2: Existing Cart", func(t *testing.T) {
		// Arrange
		mockRepo := new(MockCartRepository)
		mockQualClient := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQualClient)
		cartID := "cart-456"
		offeringID := "offering-xyz"
		qty := 1
		existingItem := domain.CartItem{ID: "item-1", OfferingID: "offering-old", Quantity: 1}

		existingCart := &domain.Cart{
			ID:      cartID,
			Status:  domain.CartStatusActive,
			Version: 5,
			Items:   []domain.CartItem{existingItem},
		}

		// Expect Get to return existing cart
		mockRepo.On("Get", ctx, cartID).Return(existingCart, nil)

		// Expect GetPrice
		mockRepo.On("GetPrice", ctx, offeringID).Return(&domain.ProductPrice{UnitAmount: 10.0, Currency: "EUR"}, nil)

		// Expect Save to be called with updated cart
		mockRepo.On("Save", ctx, mock.MatchedBy(func(c *domain.Cart) bool {
			return c.ID == cartID &&
				c.Version == 6 && // 5 + 1
				c.Status == domain.CartStatusActive &&
				len(c.Items) == 2 &&
				c.Items[1].OfferingID == offeringID
		}), mock.Anything).Return(nil)

		// Act
		err := uc.AddItem(ctx, cartID, offeringID, "", qty)

		// Assert
		assert.NoError(t, err)
		mockRepo.AssertExpectations(t)
	})
	t.Run("Should handle Get Cart error", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		mockQual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQual)
		mockRepo.On("GetPrice", ctx, "off-1").Return((*domain.ProductPrice)(nil), nil)
		mockRepo.On("Get", ctx, "cart-1").Return((*domain.Cart)(nil), errors.New("db error"))
		err := uc.AddItem(ctx, "cart-1", "off-1", "", 1)
		assert.Error(t, err)
	})

	t.Run("Should handle Get Qualification error", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		mockQual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQual)

		cart := &domain.Cart{ID: "cart-1", Status: "Active"}
		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		mockQual.On("GetSession", ctx, "sess-1").Return((usecase.QualificationSession)(nil), errors.New("rpc error"))

		err := uc.AddItem(ctx, "cart-1", "off-1", "sess-1", 1)
		assert.Error(t, err)
	})

	t.Run("Should handle Save error", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		mockQual := new(MockQualificationClient)
		uc := usecase.NewManageItemsUseCase(mockRepo, mockQual)

		cart := &domain.Cart{ID: "cart-1", Status: "Active"}
		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		mockRepo.On("GetPrice", ctx, "off-1").Return(&domain.ProductPrice{UnitAmount: 10.0, Currency: "USD"}, nil)
		mockRepo.On("Save", ctx, mock.Anything, mock.Anything).Return(errors.New("db error"))

		err := uc.AddItem(ctx, "cart-1", "off-1", "", 1)
		assert.Error(t, err)
	})
}

func TestManageItemsUseCase_RemoveItem_ErrorPaths(t *testing.T) {
	ctx := context.Background()

	t.Run("Should fail when the cart cannot be marshalled for the outbox", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(mockRepo, new(MockQualificationClient))
		// A NaN amount on a remaining item cannot be encoded as JSON.
		cart := &domain.Cart{ID: "cart-1", Items: []domain.CartItem{
			{ID: "item-1", Quantity: 1},
			{ID: "item-2", Quantity: 1, UnitAmount: math.NaN()},
		}}
		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)

		err := uc.RemoveItem(ctx, "cart-1", "item-1")

		assert.ErrorContains(t, err, "failed to marshal cart")
		mockRepo.AssertNotCalled(t, "Save", mock.Anything, mock.Anything, mock.Anything)
	})

	t.Run("Should wrap the repository error when saving fails", func(t *testing.T) {
		mockRepo := new(MockCartRepository)
		uc := usecase.NewManageItemsUseCase(mockRepo, new(MockQualificationClient))
		cart := &domain.Cart{ID: "cart-1", Items: []domain.CartItem{{ID: "item-1", Quantity: 1}}}
		mockRepo.On("Get", ctx, "cart-1").Return(cart, nil)
		mockRepo.On("Save", ctx, mock.Anything, mock.Anything).Return(errors.New("db down"))

		err := uc.RemoveItem(ctx, "cart-1", "item-1")

		assert.ErrorContains(t, err, "failed to save cart")
		assert.ErrorContains(t, err, "db down")
	})
}

func TestManageItemsUseCase_AddItem_PriceLookupFallbacks(t *testing.T) {
	ctx := context.Background()

	cases := []struct {
		name  string
		price *domain.ProductPrice
		err   error
	}{
		{"price lookup error", nil, errors.New("db error")},
		{"price not found", nil, nil},
	}
	for _, tc := range cases {
		t.Run("Should add a zero-priced EUR item on "+tc.name, func(t *testing.T) {
			mockRepo := new(MockCartRepository)
			uc := usecase.NewManageItemsUseCase(mockRepo, new(MockQualificationClient))
			mockRepo.On("Get", ctx, "cart-1").Return(&domain.Cart{ID: "cart-1"}, nil)
			if tc.err != nil {
				mockRepo.On("GetPrice", ctx, "off-1").Return(nil, tc.err)
			} else {
				mockRepo.On("GetPrice", ctx, "off-1").Return(nil, nil)
			}
			mockRepo.On("Save", ctx, mock.MatchedBy(func(c *domain.Cart) bool {
				return len(c.Items) == 1 && c.Items[0].UnitAmount == 0 &&
					c.Items[0].Currency == "EUR" && c.TotalPriceAmount == 0
			}), mock.Anything).Return(nil)

			err := uc.AddItem(ctx, "cart-1", "off-1", "", 2)

			assert.NoError(t, err)
			mockRepo.AssertExpectations(t)
		})
	}
}

// statefulRepo keeps the cart between calls so a command can be processed twice.
type statefulRepo struct {
	MockCartRepository
	cart   *domain.Cart
	saves  int
	events []domain.OutboxEvent
}

func (r *statefulRepo) Get(context.Context, string) (*domain.Cart, error) {
	c := *r.cart
	c.Items = append([]domain.CartItem(nil), r.cart.Items...)
	return &c, nil
}

func (r *statefulRepo) Save(_ context.Context, c *domain.Cart, ev []domain.OutboxEvent) error {
	r.cart, r.saves = c, r.saves+1
	r.events = append(r.events, ev...)
	return nil
}

func TestManageItemsUseCase_RemoveItem_Redelivery(t *testing.T) {
	ctx := context.Background()
	repo := &statefulRepo{cart: &domain.Cart{ID: "c", Version: 1, TotalPriceAmount: 30, Items: []domain.CartItem{
		{ID: "i1", Quantity: 1, UnitAmount: 10}, {ID: "i2", Quantity: 1, UnitAmount: 20},
	}}}
	uc := usecase.NewManageItemsUseCase(repo, new(MockQualificationClient))

	first := uc.RemoveItem(ctx, "c", "i1")
	second := uc.RemoveItem(ctx, "c", "i1") // redelivery after a lost ack

	assert.NoError(t, first)
	assert.NoError(t, second)
	assert.False(t, rabbitmq.IsPermanent(second))
	assert.Equal(t, 1, repo.saves, "the redelivery must not save again")
	assert.Len(t, repo.events, 1, "the redelivery must not emit a duplicate event")
	assert.Equal(t, 2, repo.cart.Version)
	assert.Equal(t, 20.0, repo.cart.TotalPriceAmount)
	assert.Len(t, repo.cart.Items, 1)
	assert.Equal(t, "i2", repo.cart.Items[0].ID)
}
