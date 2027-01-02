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

type updatePriceUseCase struct {
	repo ports.CartRepository
}

func NewUpdatePriceUseCase(repo ports.CartRepository) ports.UpdatePriceUseCase {
	return &updatePriceUseCase{repo: repo}
}

// UpdatePrice runs under the cart lock so it cannot interleave with AddItem/RemoveItem.
func (u *updatePriceUseCase) UpdatePrice(ctx context.Context, cmd ports.UpdateCartPriceCommand) error {
	return u.repo.WithCartLock(ctx, cmd.CartID, func(ctx context.Context) error {
		return u.updatePrice(ctx, cmd)
	})
}

func (u *updatePriceUseCase) updatePrice(ctx context.Context, cmd ports.UpdateCartPriceCommand) error {
	// 1. Load Cart
	cart, err := u.repo.Get(ctx, cmd.CartID)
	if err != nil {
		return err
	}
	if cart == nil {
		// The cart can never appear for this command: dead-letter it instead of retrying.
		return rabbitmq.Permanent(fmt.Errorf("%w: %s", ports.ErrCartNotFound, cmd.CartID))
	}

	// 2. Optimistic Locking Check
	if cmd.ForVersion != cart.Version {
		slog.WarnContext(ctx, "Ignoring stale price update",
			"cartVersion", cart.Version, "cmdVersion", cmd.ForVersion)
		return nil // Discard stale update
	}

	warnOnInconsistentOneTime(ctx, cmd)

	// 3. Apply Prices
	priceMap := make(map[string]ports.ItemPriceDTO)
	for _, p := range cmd.Items {
		priceMap[p.ItemID] = p
	}

	for i := range cart.Items {
		if p, ok := priceMap[cart.Items[i].ID]; ok {
			// Update flat fields
			cart.Items[i].UnitAmount = p.UnitAmount
			cart.Items[i].Currency = p.Currency
			cart.Items[i].TaxRate = p.TaxRate
			// The fee is replaced, not merged: a repriced item without one loses the old fee.
			setItemOneTime(&cart.Items[i], p.OneTime)
			// Replaced like the fee: a repriced item that lost its discount loses the alterations.
			cart.Items[i].PriceAlterations = alterations(p)
		}
	}

	cart.TotalPriceAmount = cmd.Total
	cart.TotalNetAmount = cmd.Net
	cart.TotalTaxAmount = cmd.Tax
	cart.TaxRate = cmd.TaxRate
	cart.TotalPriceCurrency = cmd.Currency
	cart.OneTimeAmount, cart.OneTimeNetAmount, cart.OneTimeTaxAmount, cart.OneTimeTaxRate = 0, 0, 0, 0
	if o := cmd.OneTime; o != nil {
		cart.OneTimeAmount, cart.OneTimeNetAmount, cart.OneTimeTaxAmount, cart.OneTimeTaxRate = o.Total, o.Net, o.Tax, o.TaxRate
	}
	cart.Status = domain.CartStatusActive // Back to Active

	// 4. Prepare Event (Priced)
	eventPayload, _ := json.Marshal(cart)
	events := []domain.OutboxEvent{
		{
			ID:        uuid.New().String(),
			Topic:     rabbitmq.EvtCartSessionPriced,
			Payload:   eventPayload,
			Status:    domain.OutboxStatusPending,
			CreatedAt: time.Now().UTC(),
		},
	}

	// 5. Save
	if err := u.repo.Save(ctx, cart, events); err != nil {
		return fmt.Errorf("failed to save price update: %w", err)
	}

	return nil
}

// alterations maps Pricing's discounts of an item to priceAlterations (nil when there are none).
func alterations(p ports.ItemPriceDTO) []domain.PriceAlteration {
	var out []domain.PriceAlteration
	for _, d := range p.Discounts {
		out = append(out, domain.NewPriceAlteration(d.Name, d.Amount, p.Currency))
	}
	return out
}

// setItemOneTime stores the item's one-time fee, or clears it when Pricing answered none.
func setItemOneTime(item *domain.CartItem, o *ports.OneTimeItemPrice) {
	item.OneTimeUnitAmount, item.OneTimeTaxRate, item.OneTimeNetAmount, item.OneTimeTaxAmount = 0, 0, 0, 0
	if o != nil {
		item.OneTimeUnitAmount, item.OneTimeTaxRate, item.OneTimeNetAmount, item.OneTimeTaxAmount = o.UnitAmount, o.TaxRate, o.NetAmount, o.TaxAmount
	}
}

// warnOnInconsistentOneTime logs a price update whose cart-level one-time total and per-item
// one-time fees disagree about whether there is a fee (Pricing derives both from the same items).
// It is stored as sent: rejecting it would leave the cart in Pricing with no further answer coming.
func warnOnInconsistentOneTime(ctx context.Context, cmd ports.UpdateCartPriceCommand) {
	itemFee := false
	for _, p := range cmd.Items {
		itemFee = itemFee || p.OneTime != nil
	}
	if itemFee != (cmd.OneTime != nil) {
		slog.WarnContext(ctx, "Price update has an inconsistent one-time fee: stored as sent",
			"cartId", cmd.CartID, "totalHasOneTime", cmd.OneTime != nil, "anyItemHasOneTime", itemFee)
	}
}
