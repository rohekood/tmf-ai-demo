package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/domain"
	"tmf/services/shopping-cart/internal/core/ports"

	"github.com/google/uuid"
)

type manageItemsUseCase struct {
	repo            ports.CartRepository
	qualClient      QualificationClient
	externalPricing bool
	configurator    ports.ConfigurationChecker // nil: no configuration check
}

// Option configures NewManageItemsUseCase.
type Option func(*manageItemsUseCase)

// WithExternalPricing makes the cart a reactive state machine (docs/design/03_cart_pricing_flow.md):
// AddItem adds the item unpriced (unit price 0, cart status Pricing) and publishes
// evt.cart.session.updated; the Pricing service answers with cmd.cart.price.update, which prices
// the cart and publishes evt.cart.session.priced. The qualification session and the synced
// product_prices are not read. Without the option the cart prices items itself (inline), which is
// the default until Pricing is deployed everywhere (CART_PRICING_SOURCE).
func WithExternalPricing() Option {
	return func(u *manageItemsUseCase) { u.externalPricing = true }
}

// WithConfigurationChecker makes every add ask the Product Configurator whether the cart's lines
// plus the new one may be bought together (CART_CONFIGURATOR_URL). The HTTP call runs before the
// cart lock, on a snapshot of the cart; under the lock the lines are compared with the checked ones
// and, if a concurrent command changed them, checked again, so two concurrent adds cannot each pass
// against a cart the other one is about to change. A refusal or a missing verdict fails the add
// (see ports.ConfigurationChecker); without the option nothing is checked.
func WithConfigurationChecker(c ports.ConfigurationChecker) Option {
	return func(u *manageItemsUseCase) { u.configurator = c }
}

// QualificationSession interface for session data
type QualificationSession interface {
	GetOfferingPrice(offeringID string) (price float64, currency string, eligible bool, found bool)
}

// QualificationClient interface for RPC calls
type QualificationClient interface {
	GetSession(ctx context.Context, sessionID string) (QualificationSession, error)
}

func NewManageItemsUseCase(repo ports.CartRepository, qualClient QualificationClient, opts ...Option) ports.ManageItemsUseCase {
	u := &manageItemsUseCase{
		repo:       repo,
		qualClient: qualClient,
	}
	for _, opt := range opts {
		opt(u)
	}
	return u
}

// recalculate sets the totals after the items changed. Inline, the cart is its own price source:
// the total is the sum of the item prices, with no tax (net equals the total). With external
// pricing the sum of the (net) unit prices is not the gross the customer pays, so the cart waits
// for Pricing: the totals are cleared and the status is Pricing until cmd.cart.price.update for
// this version arrives (an emptied cart has nothing to price and is Active at 0).
func (u *manageItemsUseCase) recalculate(cart *domain.Cart) {
	// A fee belongs to the priced version of the cart: the items changed, so it is cleared with the
	// other totals (Pricing answers the new one; inline pricing has no fee).
	cart.OneTimeAmount, cart.OneTimeNetAmount, cart.OneTimeTaxAmount, cart.OneTimeTaxRate = 0, 0, 0, 0
	for i := range cart.Items {
		setItemOneTime(&cart.Items[i], nil)
	}
	if u.externalPricing {
		cart.TotalPriceAmount, cart.TotalNetAmount, cart.TotalTaxAmount, cart.TaxRate = 0, 0, 0, 0
		cart.Status = domain.CartStatusPricing
		if len(cart.Items) == 0 {
			cart.Status = domain.CartStatusActive
		}
		return
	}
	var total float64
	for _, item := range cart.Items {
		total += item.UnitAmount * float64(item.Quantity)
	}
	cart.TotalPriceAmount = total
	cart.TotalNetAmount = total
	cart.TotalTaxAmount = 0
	cart.TaxRate = 0
	// Rollback safety: a cart left in Pricing by a run with CART_PRICING_SOURCE=pricing would never
	// get an answer inline, so the next add or remove recovers it. Only Pricing moves to Active:
	// any other status (Closed) is left alone.
	if cart.Status == domain.CartStatusPricing {
		cart.Status = domain.CartStatusActive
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
	u.recalculate(cart)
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

// AddItem adds the item under the cart lock so concurrent commands cannot lose an update. Inline,
// it resolves the price first (a qualification RPC must not run while the cart lock is held).
// With external pricing it resolves nothing: the item is added unpriced and Pricing answers.
func (u *manageItemsUseCase) AddItem(ctx context.Context, cartID, customerID, offeringID, qualificationSessionID string, qty int) error {
	var unitAmount float64
	var currency = "EUR"
	if !u.externalPricing {
		var err error
		unitAmount, currency, err = u.inlinePrice(ctx, cartID, offeringID, qualificationSessionID)
		if err != nil {
			return err
		}
	}

	// The configuration check is an HTTP call: it runs before the lock, on a snapshot of the cart,
	// so a slow configurator holds no pooled connection and no cart row lock. Under the lock the
	// lines are compared with the checked ones and only a changed cart is checked again.
	checked, err := u.preCheckConfiguration(ctx, cartID, offeringID, qty)
	if err != nil {
		return err
	}

	return u.repo.WithCartLock(ctx, cartID, func(ctx context.Context) error {
		return u.addItem(ctx, cartID, customerID, offeringID, qty, unitAmount, currency, checked)
	})
}

// inlinePrice is the cart's own pricing, used until the cart runs with external pricing: the
// qualification session's price, else the price synced from the catalog.
func (u *manageItemsUseCase) inlinePrice(ctx context.Context, cartID, offeringID, qualificationSessionID string) (float64, string, error) {
	if qualificationSessionID != "" {
		// Use qualification session price
		slog.InfoContext(ctx, "Using qualification session for pricing", "sessionId", qualificationSessionID)
		session, err := u.qualClient.GetSession(ctx, qualificationSessionID)
		if err != nil {
			return 0, "", fmt.Errorf("failed to get qualification session: %w", err)
		}

		price, curr, eligible, found := session.GetOfferingPrice(offeringID)
		if !found {
			return 0, "", rabbitmq.Permanent(fmt.Errorf("%w: %s", ports.ErrOfferingNotInSession, offeringID))
		}
		if !eligible {
			return 0, "", rabbitmq.Permanent(fmt.Errorf("%w: %s", ports.ErrOfferingNotEligible, offeringID))
		}
		return price, curr, nil
	}
	// Fallback: the price synced from the catalog. A synced price of 0 is a legal free
	// offering and is added as such; a missing row means the sync has not happened (yet), and
	// pricing the item at 0 would silently yield a free cart, so the add fails instead.
	price, err := u.repo.GetPrice(ctx, offeringID)
	if err != nil {
		return 0, "", fmt.Errorf("failed to look up price for offering %s: %w", offeringID, err)
	}
	if price == nil {
		// Retryable (not rabbitmq.Permanent): the evt.catalog.offering.created that syncs the
		// price may still be in flight, so the consumer's bounded retry gives it time; after
		// the retries the command is dead-lettered.
		slog.WarnContext(ctx, "Item not added: no price synced for offering yet", "cartId", cartID, "offeringId", offeringID)
		return 0, "", fmt.Errorf("%w: %s", ports.ErrPriceNotSynced, offeringID)
	}
	return price.UnitAmount, price.Currency, nil
}

func (u *manageItemsUseCase) addItem(ctx context.Context, cartID, customerID, offeringID string, qty int, unitAmount float64, currency string, checked []ports.ConfigurationLine) error {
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

	// The customer Pricing needs to price the cart (its tier); the latest non-empty one wins.
	if customerID != "" {
		cart.CustomerID = customerID
	}

	// Under the lock the cart can no longer change: the verdict obtained before it holds if the
	// lines are the ones that were checked, else (a concurrent command got in between) ask again.
	if lines := configurationLines(cart, offeringID, qty); !slices.Equal(lines, checked) {
		if err := u.checkConfiguration(ctx, cart.ID, offeringID, lines); err != nil {
			return err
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

	// 4. Recalculate Totals (inline) or wait for Pricing (external)
	u.recalculate(cart)
	if !u.externalPricing {
		cart.TotalPriceCurrency = currency // Simplify: assume single currency
	}
	cart.Version++

	// 5. Prepare Outbox Event: evt.cart.session.updated carries the whole cart (customer, items,
	// version) to Pricing, which prices exactly this version.
	eventPayload, _ := json.Marshal(cart)
	events := []domain.OutboxEvent{
		{
			ID:        uuid.New().String(),
			Topic:     rabbitmq.EvtCartSessionUpdated,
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

// configurationLines is the cart's lines plus the one being added: what the configurator is asked.
func configurationLines(cart *domain.Cart, offeringID string, qty int) []ports.ConfigurationLine {
	lines := make([]ports.ConfigurationLine, 0, len(cart.Items)+1)
	for _, item := range cart.Items {
		lines = append(lines, ports.ConfigurationLine{OfferingID: item.OfferingID, Quantity: item.Quantity})
	}
	return append(lines, ports.ConfigurationLine{OfferingID: offeringID, Quantity: qty})
}

// preCheckConfiguration checks the cart as it is now (read outside the cart lock) plus the new line
// and returns the lines it checked, or nil when no checker is configured. A cart that does not
// exist yet is checked as an empty one.
func (u *manageItemsUseCase) preCheckConfiguration(ctx context.Context, cartID, offeringID string, qty int) ([]ports.ConfigurationLine, error) {
	if u.configurator == nil {
		return nil, nil
	}
	cart, err := u.repo.Get(ctx, cartID)
	if err != nil {
		return nil, err
	}
	if cart == nil {
		cart = &domain.Cart{ID: cartID}
	}
	lines := configurationLines(cart, offeringID, qty)
	return lines, u.checkConfiguration(ctx, cartID, offeringID, lines)
}

// checkConfiguration asks the configurator about the lines. A refused configuration is permanent
// (the same command is refused again); no verdict is returned as the checker's retryable error, and
// the add never proceeds on it (fail closed).
func (u *manageItemsUseCase) checkConfiguration(ctx context.Context, cartID, offeringID string, lines []ports.ConfigurationLine) error {
	if u.configurator == nil {
		return nil
	}
	err := u.configurator.Check(ctx, lines)
	if errors.Is(err, ports.ErrConfigurationInvalid) {
		slog.WarnContext(ctx, "Item not added: configuration refused", "cartId", cartID, "offeringId", offeringID)
		return rabbitmq.Permanent(err)
	}
	return err
}
