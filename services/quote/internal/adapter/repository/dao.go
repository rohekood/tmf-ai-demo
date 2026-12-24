package repository

import "time"

// PricedCartTable is the replica of a cart as Pricing priced it. Items is the JSON array of
// domain.Item.
type PricedCartTable struct {
	CartID      string `gorm:"primaryKey"`
	CustomerID  string `gorm:"not null"`
	Version     int    `gorm:"not null"`
	Items       []byte `gorm:"type:jsonb;not null"`
	NetAmount   float64
	TaxAmount   float64
	GrossAmount float64
	TaxRate     float64
	Currency    string
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// TableName is the priced-cart replica table.
func (PricedCartTable) TableName() string { return "priced_carts" }

// QuoteTable is a stored TMF648 quote.
type QuoteTable struct {
	ID          string `gorm:"primaryKey;type:uuid"`
	CartID      string `gorm:"not null"`
	CartVersion int    `gorm:"not null"`
	CustomerID  string `gorm:"not null"`
	State       string `gorm:"not null"`
	Items       []byte `gorm:"type:jsonb;not null"`
	NetAmount   float64
	TaxAmount   float64
	GrossAmount float64
	TaxRate     float64
	Currency    string
	ValidUntil  time.Time
	AcceptedAt  *time.Time
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// TableName is the quote table.
func (QuoteTable) TableName() string { return "quotes" }
