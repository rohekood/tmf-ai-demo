package usecase

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"

	"github.com/google/uuid"
)

type manageItemsUseCase struct {
	repo       ports.CartRepository
	qualClient QualificationClient
}

// QualificationSession interface for session data
type QualificationSession interface {
	GetOfferingPrice(offeringID string) (price float64, currency string, eligible bool, found bool)
}

// QualificationClient interface for RPC calls
type QualificationClient interface {
	GetSession(ctx context.Context, sessionID string) (QualificationSession, error)
}

func NewManageItemsUseCase(repo ports.CartRepository, qualClient QualificationClient) ports.ManageItemsUseCase {
	return &manageItemsUseCase{
		repo:       repo,
		qualClient: qualClient,
	}
}

// RemoveItem runs under the cart lock: the read-modify-write of the cart must not interleave
// with another command for the same cart (see ports.CartRepository.WithCartLock).
func (u *manageItemsUseCase) RemoveItem(ctx context.Context, cartID, itemID string) error {
	return u.repo.WithCartLock(ctx, cartID, func(ctx context.Context) error {
		return u.removeItem(ctx, cartID, itemID)
	})
}

func (u *manageItemsUseCase) removeItem(ctx context.Context, cartID, itemID string) error {
	// 1. Load Cart
	cart, err := u.repo.Get(ctx, cartID)
	if err != nil {
		return err
	}
	if cart == nil {
		return rabbitmq.Permanent(fmt.Errorf("%w: %s", ports.ErrCartNotFound, cartID))
	}

	// 2. Find and Remove Item
	found := false
	newItems := make([]domain.CartItem, 0, len(cart.Items))
	for _, item := range cart.Items {
		if item.ID == itemID {
			found = true
			continue
		}
		newItems = append(newItems, item)
	}
	if !found {
		// Idempotent success: the item is already gone, which is the state RemoveItem asks
		// for. This is what a redelivery after a lost ack finds, so dead-lettering it would
		// be a spurious DLQ entry. The handler still replies (success) for it, as for any
		// removed item. Nothing changed, so no save and no outbox event: a second
		// cart-updated event would be a duplicate.
		slog.InfoContext(ctx, "Item already absent from cart, nothing to remove", "cartId", cartID, "itemId", itemID)
		return nil
	}
	cart.Items = newItems

	// 3. Recalculate Totals
	var total float64
	for _, item := range cart.Items {
		total += item.UnitAmount * float64(item.Quantity)
	}
	cart.TotalPriceAmount = total
	cart.Version++

	// 4. Prepare Outbox Event
	eventPayload, err := json.Marshal(cart)
	if err != nil {
		return fmt.Errorf("failed to marshal cart: %w", err)
	}
	events := []domain.OutboxEvent{
		{
			ID:        uuid.New().String(),
			Topic:     rabbitmq.EvtCartSessionUpdated,
			Payload:   eventPayload,
			Status:    domain.OutboxStatusPending,
			CreatedAt: time.Now().UTC(),
		},
	}

	// 5. Atomic Save
	if err := u.repo.Save(ctx, cart, events); err != nil {
		return fmt.Errorf("failed to save cart: %w", err)
	}

	return nil
}

// AddItem resolves the price first (a qualification RPC must not run while the cart lock is
// held), then adds the item under the cart lock so concurrent commands cannot lose an update.
func (u *manageItemsUseCase) AddItem(ctx context.Context, cartID, offeringID, qualificationSessionID string, qty int) error {
	// 1. Determine Price Source
	var unitAmount float64
	var currency = "EUR"

	if qualificationSessionID != "" {
		// Use qualification session price
		slog.InfoContext(ctx, "Using qualification session for pricing", "sessionId", qualificationSessionID)
		session, err := u.qualClient.GetSession(ctx, qualificationSessionID)
		if err != nil {
			return fmt.Errorf("failed to get qualification session: %w", err)
		}

		price, curr, eligible, found := session.GetOfferingPrice(offeringID)
		if !found {
			return rabbitmq.Permanent(fmt.Errorf("offering %s not found in qualification session", offeringID))
		}
		if !eligible {
			return rabbitmq.Permanent(fmt.Errorf("offering %s is not eligible in this session", offeringID))
		}
		unitAmount = price
		currency = curr
	} else {
		// Fallback: the price synced from the catalog. A synced price of 0 is a legal free
		// offering and is added as such; a missing row means the sync has not happened (yet), and
		// pricing the item at 0 would silently yield a free cart, so the add fails instead.
		price, err := u.repo.GetPrice(ctx, offeringID)
		if err != nil {
			return fmt.Errorf("failed to look up price for offering %s: %w", offeringID, err)
		}
		if price == nil {
			// Retryable (not rabbitmq.Permanent): the evt.catalog.offering.created that syncs the
			// price may still be in flight, so the consumer's bounded retry gives it time; after
			// the retries the command is dead-lettered.
			slog.WarnContext(ctx, "Item not added: no price synced for offering yet", "cartId", cartID, "offeringId", offeringID)
			return fmt.Errorf("%w: %s", ports.ErrPriceNotSynced, offeringID)
		}
		unitAmount = price.UnitAmount
		currency = price.Currency
	}

	return u.repo.WithCartLock(ctx, cartID, func(ctx context.Context) error {
		return u.addItem(ctx, cartID, offeringID, qty, unitAmount, currency)
	})
}

func (u *manageItemsUseCase) addItem(ctx context.Context, cartID, offeringID string, qty int, unitAmount float64, currency string) error {
	// 2. Load Cart
	cart, err := u.repo.Get(ctx, cartID)
	if err != nil {
		return err
	}
	if cart == nil {
		cart = &domain.Cart{
			ID:          cartID,
			Status:      domain.CartStatusActive,
			Version:     1,
			ValidForEnd: time.Now().UTC().Add(24 * time.Hour),
			Items:       []domain.CartItem{},
		}
	}

	// 3. Add Item Logic
	newItem := domain.CartItem{
		ID:         uuid.New().String(),
		CartID:     cartID,
		OfferingID: offeringID,
		Quantity:   qty,
		UnitAmount: unitAmount,
		Currency:   currency,
	}
	cart.Items = append(cart.Items, newItem)

	// 4. Recalculate Totals (Inline Pricing)
	var total float64
	for _, item := range cart.Items {
		total += item.UnitAmount * float64(item.Quantity)
	}
	cart.TotalPriceAmount = total
	cart.TotalPriceCurrency = currency // Simplify: assume single currency

	cart.Version++
	// Status remains Active because pricing is done!

	// 5. Prepare Outbox Event (Cart Updated & Priced)
	eventPayload, _ := json.Marshal(cart)
	events := []domain.OutboxEvent{
		{
			ID:        uuid.New().String(),
			Topic:     rabbitmq.EvtCartSessionUpdated, // Subscribers (if any) get the full priced cart
			Payload:   eventPayload,
			Status:    domain.OutboxStatusPending,
			CreatedAt: time.Now().UTC(),
		},
	}

	// 6. Atomic Save
	if err := u.repo.Save(ctx, cart, events); err != nil {
		return fmt.Errorf("failed to save cart: %w", err)
	}

	return nil
}
