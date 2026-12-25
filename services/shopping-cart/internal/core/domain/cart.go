package domain

import (
	"encoding/json"
	"time"
)

type Cart struct {
	ID         string     `json:"id"`
	CustomerID string     `json:"customerId"`
	Items      []CartItem `json:"items"`
	Status     string     `json:"status"` // Active, Pricing (waiting for Pricing's answer), Closed
	TotalPrice float64    `json:"totalPrice"`
	// TotalPriceAmount is what the customer pays: the GROSS total (net + VAT) once Pricing has
	// priced the cart. TotalNetAmount, TotalTaxAmount and TaxRate explain it (gross = net + tax).
	// Without Pricing (inline pricing) there is no tax: net equals the total, tax and rate are 0.
	TotalPriceAmount   float64 `json:"totalPriceAmount"`
	TotalNetAmount     float64 `json:"totalNetAmount"`
	TotalTaxAmount     float64 `json:"totalTaxAmount"`
	TaxRate            float64 `json:"taxRate"`
	TotalPriceCurrency string  `json:"totalPriceCurrency"`
	// The one-time fee total (an install fee, owner decision 2026-12-24): a separate price next to
	// the recurring total above, which never includes it; zero when no item has a fee. Charged
	// once, with the first bill; in the currency of TotalPriceCurrency. Exposed only as the
	// oneTime entry of cartTotalPrice (see MarshalJSON), never as a flat field.
	OneTimeAmount    float64   `json:"-"` // gross: OneTimeNetAmount + OneTimeTaxAmount
	OneTimeNetAmount float64   `json:"-"`
	OneTimeTaxAmount float64   `json:"-"`
	OneTimeTaxRate   float64   `json:"-"`
	Version          int       `json:"version"`
	ValidForEnd      time.Time `json:"validForEnd"`
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

const (
	CartStatusActive  = "Active"
	CartStatusPricing = "Pricing"
	CartStatusClosed  = "Closed"
)

type CartItem struct {
	ID         string  `json:"id"`
	CartID     string  `json:"cartId"`
	OfferingID string  `json:"offeringId"`
	Quantity   int     `json:"quantity"`
	UnitPrice  float64 `json:"unitPrice"`
	UnitAmount float64 `json:"unitAmount"`
	Currency   string  `json:"currency"`
	// TaxRate is the VAT rate (a fraction) Pricing answered for the recurring UnitAmount; exposed
	// as the taxRate of the recurring itemPrice entry (see MarshalJSON), which Rating reads. nil =
	// unknown (priced before migration 000006, or Pricing sent none): the entry then omits taxRate,
	// so an unknown rate is never mistaken for a real 0 (no VAT).
	TaxRate       *float64          `json:"-"`
	ProductConfig map[string]string `json:"productConfig"`
	// The item's one-time fee (an install fee) as Pricing answered it, next to the recurring
	// UnitAmount; all zero when the offering has none. In Currency. Exposed as the oneTime entry
	// of itemPrice (see MarshalJSON).
	OneTimeUnitAmount float64 `json:"-"` // net fee of one unit
	OneTimeTaxRate    float64 `json:"-"`
	OneTimeNetAmount  float64 `json:"-"` // OneTimeUnitAmount x Quantity
	OneTimeTaxAmount  float64 `json:"-"`
}

// Price types of the TMF663 price entries.
const (
	PriceTypeRecurring = "recurring"
	PriceTypeOneTime   = "oneTime"
)

// HasOneTime reports whether the item carries a one-time fee.
func (c CartItem) HasOneTime() bool { return c.OneTimeUnitAmount > 0 }

// HasOneTime reports whether the cart carries a one-time fee.
func (c Cart) HasOneTime() bool { return c.OneTimeNetAmount > 0 }

// MarshalJSON adds cartTotalPrice (TMF663): the recurring total and, only when the cart has a
// fee, a oneTime total next to it. The flat recurring fields are unchanged, so a consumer reading
// totalPriceAmount (BFF, UI, POCV, quote) keeps working; cartTotalPrice[0] is always recurring.
func (c Cart) MarshalJSON() ([]byte, error) {
	type Alias Cart
	totals := []map[string]any{{
		"priceType": PriceTypeRecurring, "amount": c.TotalPriceAmount, "netAmount": c.TotalNetAmount,
		"taxAmount": c.TotalTaxAmount, "taxRate": c.TaxRate, "currency": c.TotalPriceCurrency,
	}}
	if c.HasOneTime() {
		totals = append(totals, map[string]any{
			"priceType": PriceTypeOneTime, "amount": c.OneTimeAmount, "netAmount": c.OneTimeNetAmount,
			"taxAmount": c.OneTimeTaxAmount, "taxRate": c.OneTimeTaxRate, "currency": c.TotalPriceCurrency,
		})
	}
	return json.Marshal(&struct {
		Alias
		CartTotalPrice []map[string]any `json:"cartTotalPrice"`
	}{Alias: Alias(c), CartTotalPrice: totals})
}

// MarshalJSON keeps the flat recurring price (the item shape POCV forwards to inventory, see
// docs/interfaces/inventory.json) and adds itemPrice (TMF663), always present like cartTotalPrice:
// the recurring price first, then the oneTime price only when the item has a fee. A consumer of
// the flat fields is unaffected; the recurring entry repeats the flat price.
func (c CartItem) MarshalJSON() ([]byte, error) {
	type Alias CartItem
	recurring := map[string]any{"priceType": PriceTypeRecurring, "unitPrice": c.UnitAmount, "currency": c.Currency}
	if c.TaxRate != nil {
		recurring["taxRate"] = *c.TaxRate
	}
	itemPrice := []map[string]any{recurring}
	if c.HasOneTime() {
		itemPrice = append(itemPrice, map[string]any{
			"priceType": PriceTypeOneTime, "unitPrice": c.OneTimeUnitAmount, "currency": c.Currency,
			"taxRate": c.OneTimeTaxRate, "netAmount": c.OneTimeNetAmount, "taxAmount": c.OneTimeTaxAmount,
		})
	}
	return json.Marshal(&struct {
		Alias
		Price     map[string]any   `json:"price"`
		ItemPrice []map[string]any `json:"itemPrice"`
	}{
		Alias:     (Alias)(c),
		Price:     map[string]any{"amount": c.UnitAmount, "currency": c.Currency},
		ItemPrice: itemPrice,
	})
}

// Events
type CartUpdatedEvent struct {
	CartID     string     `json:"cartId"`
	CustomerID string     `json:"customerId"`
	Items      []CartItem `json:"items"`
}

type ProductPrice struct {
	ID         string    `json:"id"` // This is the OfferingID
	UnitAmount float64   `json:"unitAmount"`
	Currency   string    `json:"currency"`
	UpdatedAt  time.Time `json:"updatedAt"`
}
