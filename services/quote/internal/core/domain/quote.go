// Package domain holds the Quote entities and rules, free of any framework.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Quote states (TMF648 Quote.state). A quote is created `approved`: it is priced by Pricing and
// waits for the customer, who can accept it (`accepted`), reject it (`rejected`) or cancel it
// (`cancelled`); the three are final. An approved quote past its validity is reported as
// `cancelled` too (TMF648 has no expired state) without being rewritten.
const (
	StateApproved  = "approved"
	StateAccepted  = "accepted"
	StateRejected  = "rejected"
	StateCancelled = "cancelled"
)

// The priceTypes of the cart's price entries (TMF663), pinned to the cart's constants by a
// contract test.
const (
	priceTypeRecurring = "recurring"
	priceTypeOneTime   = "oneTime"
)

var (
	// ErrInvalidEvent marks an event that can never be processed, however often it is
	// redelivered: the caller dead-letters it instead of retrying.
	ErrInvalidEvent = errors.New("invalid cart event")
	// ErrInvalidRequest is a quote request the service cannot honour as written.
	ErrInvalidRequest = errors.New("invalid quote request")
	// ErrNotFound is returned when no quote has the requested id.
	ErrNotFound = errors.New("quote not found")
	// ErrCartNotPriced is returned when Pricing has not priced the cart (no priced cart is known)
	// or the priced cart has no items.
	ErrCartNotPriced = errors.New("cart is not priced")
	// ErrCartPricingPending is returned when the cart changed after the version Pricing last
	// priced: the replica's prices are stale until Pricing answers for the newer version.
	ErrCartPricingPending = errors.New("cart pricing is pending")
	// ErrQuoteExpired is returned when an unaccepted quote is past its validity.
	ErrQuoteExpired = errors.New("quote has expired")
	// ErrInvalidTransition is returned when the quote's state does not allow the requested one
	// (for example accepting a rejected quote, or rejecting an accepted one).
	ErrInvalidTransition = errors.New("invalid quote state transition")
)

// Item is one priced line of a cart, as Pricing priced it.
type Item struct {
	ID         string  `json:"id"`
	OfferingID string  `json:"offeringId"`
	Quantity   int     `json:"quantity"`
	UnitAmount float64 `json:"unitAmount"`
	Currency   string  `json:"currency"`
	// TaxRate is the VAT rate (a fraction) Pricing answered for the recurring UnitAmount, read from
	// the cart's recurring itemPrice entry; Rating needs it to rate an order started from the
	// quote. nil = unknown (an item priced before the cart published it, or a quote accepted
	// before this field existed): absent from the JSON, never defaulted to 0, which is a real 0%
	// rate. VAT comes from the catalog's tax category, so an unknown rate is passed on as unknown.
	TaxRate *float64 `json:"taxRate,omitempty"`
	// OneTime is the item's one-time fee (an install fee) next to the recurring UnitAmount; nil
	// when the offering has none. Net of VAT, in Currency; absent from the JSON when nil.
	OneTime *OneTimeFee `json:"oneTime,omitempty"`
	// PriceAlterations explain UnitAmount: the tier discount and campaigns (TMF622/TMF663
	// priceAlteration of the cart's recurring itemPrice entry), per unit, copied as the cart
	// published them. Absent from the JSON when the item was not discounted.
	PriceAlterations []PriceAlteration `json:"priceAlteration,omitempty"`
}

// PriceAlteration is a priceAlteration of the recurring price of one unit, in the shape the cart
// publishes (docs/interfaces/shopping-cart.json): a negative duty-free amount.
type PriceAlteration struct {
	Name      string          `json:"name"`
	PriceType string          `json:"priceType"`
	Price     AlterationPrice `json:"price"`
}

// AlterationPrice is the price of a PriceAlteration.
type AlterationPrice struct {
	DutyFreeAmount Money `json:"dutyFreeAmount"`
}

// Money is a TMF amount with its currency.
type Money struct {
	Unit  string  `json:"unit"`
	Value float64 `json:"value"`
}

// OneTimeFee is the oneTime price of an item as the cart carries it (itemPrice[] with priceType
// oneTime): the net fee of one unit, the VAT rate, and the line's net and VAT (x quantity).
type OneTimeFee struct {
	UnitAmount float64 `json:"unitAmount"`
	TaxRate    float64 `json:"taxRate"`
	Net        float64 `json:"netAmount"`
	Tax        float64 `json:"taxAmount"`
}

// OneTimeTotal is the oneTime entry of the cart's total price (cartTotalPrice[]): the total of the
// one-time fees, charged once with the first bill, in the totals' currency. VAT applies to it; the
// customer-tier discount and campaigns do not.
type OneTimeTotal struct {
	Net     float64 `json:"net"`
	Tax     float64 `json:"tax"`
	Gross   float64 `json:"gross"`
	TaxRate float64 `json:"taxRate"`
}

// Totals are the priced cart's totals: gross = net + tax (Pricing's tax is exclusive).
type Totals struct {
	Net      float64 `json:"net"`
	Tax      float64 `json:"tax"`
	Gross    float64 `json:"gross"`
	TaxRate  float64 `json:"taxRate"`
	Currency string  `json:"currency"`
	// OneTime is the total of the one-time fees, a separate price next to the recurring total
	// above (which never includes it); nil when the cart has no fee.
	OneTime *OneTimeTotal `json:"oneTime,omitempty"`
}

// PricedCart is the replica of a cart as Pricing last priced it (evt.cart.session.priced).
type PricedCart struct {
	CartID     string
	CustomerID string
	// Version is the cart version the prices are for; a replica row is only replaced by the same
	// or a newer version, so a redelivered older event cannot roll the prices back.
	Version int
	Items   []Item
	Totals  Totals
}

// ParsePricedCart reads the payload of evt.cart.session.priced (the shopping cart as JSON, see
// docs/interfaces/quote.json). A payload that is not JSON or has no cart id can never be
// processed (ErrInvalidEvent).
func ParsePricedCart(payload []byte) (PricedCart, error) {
	var c struct {
		ID         string `json:"id"`
		CustomerID string `json:"customerId"`
		Version    int    `json:"version"`
		Items      []struct {
			Item
			ItemPrice []struct {
				PriceType string   `json:"priceType"`
				UnitPrice float64  `json:"unitPrice"`
				TaxRate   *float64 `json:"taxRate"`
				Net       float64  `json:"netAmount"`
				Tax       float64  `json:"taxAmount"`
				// PriceAlteration is on the recurring entry of a discounted item.
				PriceAlteration []PriceAlteration `json:"priceAlteration"`
			} `json:"itemPrice"`
		} `json:"items"`
		TotalPrice []struct {
			PriceType string  `json:"priceType"`
			Amount    float64 `json:"amount"`
			Net       float64 `json:"netAmount"`
			Tax       float64 `json:"taxAmount"`
			TaxRate   float64 `json:"taxRate"`
		} `json:"cartTotalPrice"`
		Gross    float64 `json:"totalPriceAmount"`
		Net      float64 `json:"totalNetAmount"`
		Tax      float64 `json:"totalTaxAmount"`
		TaxRate  float64 `json:"taxRate"`
		Currency string  `json:"totalPriceCurrency"`
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return PricedCart{}, fmt.Errorf("%w: %v", ErrInvalidEvent, err)
	}
	if c.ID == "" {
		return PricedCart{}, fmt.Errorf("%w: the cart has no id", ErrInvalidEvent)
	}
	totals := Totals{Net: c.Net, Tax: c.Tax, Gross: c.Gross, TaxRate: c.TaxRate, Currency: strings.TrimSpace(c.Currency)}
	for _, p := range c.TotalPrice {
		if p.PriceType == priceTypeOneTime {
			totals.OneTime = &OneTimeTotal{Net: p.Net, Tax: p.Tax, Gross: p.Amount, TaxRate: p.TaxRate}
		}
	}
	items := make([]Item, len(c.Items))
	for i, ci := range c.Items {
		items[i] = ci.Item
		// The cart once published its CHAR(3) currency blank-padded for unpriced carts: trim it.
		items[i].Currency = strings.TrimSpace(ci.Currency)
		items[i].OneTime = nil
		items[i].TaxRate = nil
		items[i].PriceAlterations = nil
		for _, p := range ci.ItemPrice {
			switch p.PriceType {
			case priceTypeRecurring:
				items[i].TaxRate = p.TaxRate
				items[i].PriceAlterations = p.PriceAlteration
			case priceTypeOneTime:
				var rate float64
				if p.TaxRate != nil {
					rate = *p.TaxRate
				}
				items[i].OneTime = &OneTimeFee{UnitAmount: p.UnitPrice, TaxRate: rate, Net: p.Net, Tax: p.Tax}
			}
		}
	}
	return PricedCart{CartID: c.ID, CustomerID: c.CustomerID, Version: c.Version, Items: items, Totals: totals}, nil
}

// ParseCartUpdated reads cart id and version from the payload of evt.cart.session.updated (the
// whole cart as JSON, docs/interfaces/quote.json). A payload that is not JSON or has no cart id
// can never be processed (ErrInvalidEvent).
func ParseCartUpdated(payload []byte) (cartID string, version int, err error) {
	var c struct {
		ID      string `json:"id"`
		Version int    `json:"version"`
	}
	if err := json.Unmarshal(payload, &c); err != nil {
		return "", 0, fmt.Errorf("%w: %v", ErrInvalidEvent, err)
	}
	if c.ID == "" {
		return "", 0, fmt.Errorf("%w: the cart has no id", ErrInvalidEvent)
	}
	return c.ID, c.Version, nil
}

// Quote is a TMF648 quote: a snapshot of a priced cart with a validity window.
type Quote struct {
	ID          string
	CartID      string
	CartVersion int
	CustomerID  string
	// State is the stored state (approved, accepted, rejected or cancelled); see EffectiveState.
	State      string
	Items      []Item
	Totals     Totals
	CreatedAt  time.Time
	ValidUntil time.Time
	AcceptedAt *time.Time
}

// EffectiveState is the state a client sees at now: an approved quote past ValidUntil is
// cancelled; a quote that was accepted, rejected or cancelled keeps its state.
func (q Quote) EffectiveState(now time.Time) string {
	if q.State == StateApproved && !now.Before(q.ValidUntil) {
		return StateCancelled
	}
	return q.State
}

// NewQuote snapshots a priced cart into an approved quote valid for validity from now. A cart
// with no items cannot be quoted (ErrCartNotPriced).
func NewQuote(id string, c PricedCart, now time.Time, validity time.Duration) (Quote, error) {
	if len(c.Items) == 0 {
		return Quote{}, fmt.Errorf("%w: cart %s has no items", ErrCartNotPriced, c.CartID)
	}
	now = now.UTC()
	return Quote{
		ID: id, CartID: c.CartID, CartVersion: c.Version, CustomerID: c.CustomerID,
		State: StateApproved, Items: c.Items, Totals: c.Totals,
		CreatedAt: now, ValidUntil: now.Add(validity),
	}, nil
}
