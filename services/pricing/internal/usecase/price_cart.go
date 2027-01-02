package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pricing/internal/core/domain"
	"tmf/services/pricing/internal/core/ports"

	"github.com/google/uuid"
)

type priceCart struct {
	repo ports.Repository
	tax  domain.TaxTable
}

// outcome is what pricing one cart session came to.
type outcome int

const (
	// outcomeSkipped: nothing a replica write could fix (no customer, nothing to price).
	outcomeSkipped outcome = iota
	// outcomeWaiting: a replica row (the customer's tier, an offering's price) is missing or
	// unusable; a later replica write may make the cart priceable.
	outcomeWaiting
	// outcomePriced: the answer was written to the outbox.
	outcomePriced
)

// NewPriceCartUseCase returns the use case that prices a cart from the replicas, adding VAT at
// the rates of the tax table (see domain.TaxTable).
func NewPriceCartUseCase(repo ports.Repository, tax domain.TaxTable) ports.PriceCartUseCase {
	return &priceCart{repo: repo, tax: tax}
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
	// TaxRate is the VAT rate applied to this item; the cart ignores it today.
	TaxRate float64 `json:"taxRate"`
	// OneTime is the item's one-time fee (an install fee), a separate price next to the
	// recurring unitPrice; absent when the offering has none. Additive: a consumer that does
	// not read it prices the recurring part exactly as before.
	OneTime *oneTimePriceMessage `json:"oneTime,omitempty"`
}

// oneTimePriceMessage is the one-time fee of an item: unitPrice is the net fee of one unit,
// netAmount that of the line (x quantity) and taxAmount the tax of the line at taxRate (the
// rate of the fee's own tax category). The tier discount and campaigns never apply to it.
type oneTimePriceMessage struct {
	PriceType string  `json:"priceType"`
	UnitPrice float64 `json:"unitPrice"`
	Currency  string  `json:"currency"`
	TaxRate   float64 `json:"taxRate"`
	NetAmount float64 `json:"netAmount"`
	TaxAmount float64 `json:"taxAmount"`
}

// oneTimeTotalMessage is the total of the one-time fees of the cart, charged once with the first
// bill; amount is gross like the recurring totalPrice.amount. When fee rates are mixed taxRate is
// the effective rate, and taxAmount is authoritative.
type oneTimeTotalMessage struct {
	PriceType string  `json:"priceType"`
	Amount    float64 `json:"amount"`
	NetAmount float64 `json:"netAmount"`
	TaxAmount float64 `json:"taxAmount"`
	TaxRate   float64 `json:"taxRate"`
	Currency  string  `json:"currency"`
}

const priceTypeOneTime = "oneTime"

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
	// OneTime is the total of the one-time fees next to this recurring total; absent when no
	// item has a fee. The recurring amounts above never include it.
	OneTime *oneTimeTotalMessage `json:"oneTime,omitempty"`
}

// PriceCart answers a cart change with a price for exactly that version of the cart. It only
// answers when it can price the whole cart: a cart without a customer is left with the prices
// it has (logged, not an error: a redelivery would not change the outcome) until its next
// change. A cart waiting for a replica row (the customer's tier, an offering's price) is
// remembered as pending and priced when that row arrives (see NewRepriceUseCase).
func (u *priceCart) PriceCart(ctx context.Context, session domain.CartSession) error {
	res, err := u.price(ctx, session)
	if err != nil {
		return err
	}
	if res == outcomeWaiting {
		return u.repo.SavePendingCart(ctx, session)
	}
	return nil
}

// price prices one cart session and writes the answer to the outbox; on an answer it also drops
// the pending record of that version (and older ones).
func (u *priceCart) price(ctx context.Context, session domain.CartSession) (outcome, error) {
	if session.CustomerID == "" {
		slog.InfoContext(ctx, "Cart has no customer, not priced", "cartId", session.CartID, "version", session.Version)
		return outcomeSkipped, nil
	}
	tier, found, err := u.repo.GetCustomerTier(ctx, session.CustomerID)
	if err != nil {
		return outcomeSkipped, err
	}
	if !found {
		slog.InfoContext(ctx, "Customer tier not replicated, cart not priced",
			"cartId", session.CartID, "customerId", session.CustomerID)
		return outcomeWaiting, nil
	}

	ids := make([]string, 0, len(session.Items))
	for _, item := range session.Items {
		ids = append(ids, item.OfferingID)
	}
	// The customer's country is the tax region; without one the category's rate for every region applies.
	session.Region, err = u.repo.GetCustomerCountry(ctx, session.CustomerID)
	if err != nil {
		return outcomeSkipped, err
	}
	prices, err := u.repo.GetPrices(ctx, ids)
	if err != nil {
		return outcomeSkipped, err
	}

	campaigns, err := u.repo.GetCampaigns(ctx)
	if err != nil {
		return outcomeSkipped, err
	}

	update, err := domain.Calculate(session, prices, tier, campaigns, time.Now().UTC(), u.tax)
	if err != nil {
		// Calculate fails only with domain.ErrNothingToPrice, ErrNoPrice or ErrMixedCurrency:
		// facts about this cart and the replicas that a redelivery would not change. A new
		// replica row can change the last two, not the first.
		slog.InfoContext(ctx, "Cart cannot be priced yet", "cartId", session.CartID, "version", session.Version, "reason", err.Error())
		if errors.Is(err, domain.ErrNothingToPrice) {
			return outcomeSkipped, nil
		}
		return outcomeWaiting, nil
	}

	// Marshalling plain structs of strings and numbers cannot fail.
	payload, _ := json.Marshal(toMessage(update))
	if err := u.repo.SaveEvents(ctx, []domain.OutboxEvent{{
		ID:        uuid.New().String(),
		Topic:     rabbitmq.CmdCartPriceUpdate,
		Payload:   payload,
		Status:    domain.OutboxStatusPending,
		CreatedAt: time.Now().UTC(),
	}}); err != nil {
		return outcomeSkipped, err
	}
	return outcomePriced, u.repo.DeletePendingCart(ctx, session.CartID, session.Version)
}

type repricer struct{ priceCart }

// NewRepriceUseCase returns the use case that prices the carts left pending because a replica
// row was missing, once that row arrives.
func NewRepriceUseCase(repo ports.Repository, tax domain.TaxTable) ports.RepriceUseCase {
	return &repricer{priceCart{repo: repo, tax: tax}}
}

func (u *repricer) RepriceCustomer(ctx context.Context, customerID string) error {
	carts, err := u.repo.PendingCartsOfCustomer(ctx, customerID)
	if err != nil {
		return err
	}
	return u.each(ctx, carts)
}

func (u *repricer) RepriceOfferings(ctx context.Context, offeringIDs []string) error {
	carts, err := u.repo.PendingCartsWithOfferings(ctx, offeringIDs)
	if err != nil {
		return err
	}
	return u.each(ctx, carts)
}

// each prices every pending cart; one that is still waiting stays pending. The first failure
// stops the loop and is returned, so the replica event is redelivered and the rest is retried
// (answers already written are idempotent: the cart applies a version once).
func (u *repricer) each(ctx context.Context, carts []domain.CartSession) error {
	for _, c := range carts {
		if _, err := u.price(ctx, c); err != nil {
			return err
		}
	}
	return nil
}

func toMessage(u domain.PriceUpdate) priceUpdateMessage {
	msg := priceUpdateMessage{
		CartID:     u.CartID,
		ForVersion: u.ForVersion,
		TotalPrice: moneyMessage{Amount: u.TotalAmount, NetAmount: u.NetAmount, TaxAmount: u.TaxAmount,
			TaxRate: u.TaxRate, Currency: u.Currency},
	}
	for _, p := range u.Items {
		item := itemPriceMessage{ItemID: p.ItemID, UnitPrice: p.UnitPrice, Currency: p.Currency, TaxRate: p.TaxRate}
		for _, d := range p.Discounts {
			item.Discounts = append(item.Discounts, discountMessage{Name: d.Name, Amount: d.Amount})
		}
		if f := p.OneTime; f != nil {
			item.OneTime = &oneTimePriceMessage{PriceType: priceTypeOneTime, UnitPrice: f.UnitPrice, Currency: f.Currency,
				TaxRate: f.TaxRate, NetAmount: f.NetAmount, TaxAmount: f.TaxAmount}
		}
		msg.ItemPrices = append(msg.ItemPrices, item)
	}
	if f := u.OneTime; f != nil {
		msg.TotalPrice.OneTime = &oneTimeTotalMessage{PriceType: priceTypeOneTime, Amount: f.TotalAmount, NetAmount: f.NetAmount,
			TaxAmount: f.TaxAmount, TaxRate: f.TaxRate, Currency: f.Currency}
	}
	return msg
}
