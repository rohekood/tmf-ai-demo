package usecase

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"

	"github.com/google/uuid"
)

type priceCart struct {
	repo    ports.Repository
	vatRate float64
}

// NewPriceCartUseCase returns the use case that prices a cart from the replicas, adding VAT at
// vatRate (a fraction; 0 means no tax).
func NewPriceCartUseCase(repo ports.Repository, vatRate float64) ports.PriceCartUseCase {
	return &priceCart{repo: repo, vatRate: vatRate}
}

// priceUpdateMessage is the cmd.cart.price.update payload the cart consumes
// (docs/design/03_cart_pricing_flow.md s.3.3). The cart ignores the discounts: they only
// explain the unit price. totalPrice.amount is the gross total (the design's "taxIncluded"
// value); the cart takes it and ignores netAmount, taxAmount and taxRate, which explain it.
type priceUpdateMessage struct {
	CartID     string             `json:"cartId"`
	ForVersion int                `json:"forVersion"`
	ItemPrices []itemPriceMessage `json:"itemPrices"`
	TotalPrice moneyMessage       `json:"totalPrice"`
}

type itemPriceMessage struct {
	ItemID    string            `json:"itemId"`
	UnitPrice float64           `json:"unitPrice"`
	Currency  string            `json:"currency"`
	Discounts []discountMessage `json:"discounts,omitempty"`
}

type discountMessage struct {
	Name   string  `json:"name"`
	Amount float64 `json:"amount"`
}

type moneyMessage struct {
	Amount    float64 `json:"amount"`
	NetAmount float64 `json:"netAmount"`
	TaxAmount float64 `json:"taxAmount"`
	TaxRate   float64 `json:"taxRate"`
	Currency  string  `json:"currency"`
}

// PriceCart answers a cart change with a price for exactly that version of the cart. It only
// answers when it can price the whole cart: a cart without a customer, a customer or an
// offering the replicas do not know yet is left with the prices it has (logged, not an error:
// a redelivery would not change the outcome) and is priced when its next change arrives.
func (u *priceCart) PriceCart(ctx context.Context, session domain.CartSession) error {
	if session.CustomerID == "" {
		slog.InfoContext(ctx, "Cart has no customer, not priced", "cartId", session.CartID, "version", session.Version)
		return nil
	}
	tier, found, err := u.repo.GetCustomerTier(ctx, session.CustomerID)
	if err != nil {
		return err
	}
	if !found {
		slog.InfoContext(ctx, "Customer tier not replicated, cart not priced",
			"cartId", session.CartID, "customerId", session.CustomerID)
		return nil
	}

	ids := make([]string, 0, len(session.Items))
	for _, item := range session.Items {
		ids = append(ids, item.OfferingID)
	}
	prices, err := u.repo.GetPrices(ctx, ids)
	if err != nil {
		return err
	}

	update, err := domain.Calculate(session, prices, tier, u.vatRate)
	if err != nil {
		// Calculate fails only with domain.ErrNothingToPrice, ErrNoPrice or ErrMixedCurrency:
		// facts about this cart and the replicas that a redelivery would not change.
		slog.InfoContext(ctx, "Cart cannot be priced yet", "cartId", session.CartID, "version", session.Version, "reason", err.Error())
		return nil
	}

	// Marshalling plain structs of strings and numbers cannot fail.
	payload, _ := json.Marshal(toMessage(update))
	return u.repo.SaveEvents(ctx, []domain.OutboxEvent{{
		ID:        uuid.New().String(),
		Topic:     rabbitmq.CmdCartPriceUpdate,
		Payload:   payload,
		Status:    domain.OutboxStatusPending,
		CreatedAt: time.Now().UTC(),
	}})
}

func toMessage(u domain.PriceUpdate) priceUpdateMessage {
	msg := priceUpdateMessage{
		CartID:     u.CartID,
		ForVersion: u.ForVersion,
		TotalPrice: moneyMessage{Amount: u.TotalAmount, NetAmount: u.NetAmount, TaxAmount: u.TaxAmount,
			TaxRate: u.TaxRate, Currency: u.Currency},
	}
	for _, p := range u.Items {
		item := itemPriceMessage{ItemID: p.ItemID, UnitPrice: p.UnitPrice, Currency: p.Currency}
		for _, d := range p.Discounts {
			item.Discounts = append(item.Discounts, discountMessage{Name: d.Name, Amount: d.Amount})
		}
		msg.ItemPrices = append(msg.ItemPrices, item)
	}
	return msg
}
