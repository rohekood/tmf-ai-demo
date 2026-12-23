package ports

import (
	"context"
	"errors"

	"tmf/services/shopping-cart/internal/core/domain"
)

// ErrCartNotFound is returned (wrapped) by use cases for a command on a cart that does not exist.
// Such a command can never succeed, so it is also marked rabbitmq.Permanent.
var ErrCartNotFound = errors.New("cart not found")

// Primary Port (Use Cases)
type ManageItemsUseCase interface {
	AddItem(ctx context.Context, cartID, offeringID, qualificationSessionID string, qty int) error
	RemoveItem(ctx context.Context, cartID, itemID string) error
}

type SyncCatalogUseCase interface {
	SyncOffering(ctx context.Context, offeringID string, price float64, currency string) error
}

type UpdatePriceUseCase interface {
	UpdatePrice(ctx context.Context, cmd UpdateCartPriceCommand) error
}

type UpdateCartPriceCommand struct {
	CartID     string
	ForVersion int
	Items      []ItemPriceDTO
	Total      float64
	Currency   string
}

type ItemPriceDTO struct {
	ItemID     string
	UnitAmount float64
	Currency   string
}

// Secondary Port (Repository)
type CartRepository interface {
	Get(ctx context.Context, id string) (*domain.Cart, error)
	Save(ctx context.Context, cart *domain.Cart, events []domain.OutboxEvent) error

	// WithCartLock runs fn in a transaction holding a per-cart lock. Get and Save called with
	// the ctx passed to fn join that transaction, making read-modify-write commands atomic
	// across replicas.
	WithCartLock(ctx context.Context, cartID string, fn func(ctx context.Context) error) error

	// Pricing Support
	GetPrice(ctx context.Context, offeringID string) (*domain.ProductPrice, error)
	UpsertPrice(ctx context.Context, price *domain.ProductPrice) error
}
