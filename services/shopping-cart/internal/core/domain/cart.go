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
	TotalPriceAmount   float64   `json:"totalPriceAmount"`
	TotalNetAmount     float64   `json:"totalNetAmount"`
	TotalTaxAmount     float64   `json:"totalTaxAmount"`
	TaxRate            float64   `json:"taxRate"`
	TotalPriceCurrency string    `json:"totalPriceCurrency"`
	Version            int       `json:"version"`
	ValidForEnd        time.Time `json:"validForEnd"`
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

const (
	CartStatusActive  = "Active"
	CartStatusPricing = "Pricing"
	CartStatusClosed  = "Closed"
)

type CartItem struct {
	ID            string            `json:"id"`
	CartID        string            `json:"cartId"`
	OfferingID    string            `json:"offeringId"`
	Quantity      int               `json:"quantity"`
	UnitPrice     float64           `json:"unitPrice"`
	UnitAmount    float64           `json:"unitAmount"`
	Currency      string            `json:"currency"`
	ProductConfig map[string]string `json:"productConfig"`
}

func (c CartItem) MarshalJSON() ([]byte, error) {
	type Alias CartItem
	return json.Marshal(&struct {
		Alias
		Price map[string]any `json:"price"`
	}{
		Alias: (Alias)(c),
		Price: map[string]any{
			"amount":   c.UnitAmount,
			"currency": c.Currency,
		},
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
