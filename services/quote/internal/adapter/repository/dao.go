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
	// OneTime is the JSON of domain.OneTimeTotal; NULL when the cart has no one-time fee.
	OneTime   []byte `gorm:"type:jsonb"`
	CreatedAt time.Time
	UpdatedAt time.Time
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
	// OneTime is the JSON of domain.OneTimeTotal; NULL when the cart has no one-time fee.
	OneTime    []byte `gorm:"type:jsonb"`
	ValidUntil time.Time
	AcceptedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// TableName is the quote table.
func (QuoteTable) TableName() string { return "quotes" }

// CartVersionTable is the highest cart version announced per cart.
type CartVersionTable struct {
	CartID    string `gorm:"primaryKey"`
	Version   int    `gorm:"not null"`
	UpdatedAt time.Time
}

// TableName is the cart-version table.
func (CartVersionTable) TableName() string { return "cart_versions" }

// OutboxTable is the transactional outbox.
type OutboxTable struct {
	ID        string `gorm:"primaryKey;type:uuid"`
	Topic     string `gorm:"not null"`
	Payload   []byte `gorm:"type:jsonb;not null"`
	Status    string `gorm:"default:'PENDING'"` // must equal domain.OutboxStatusPending (tags cannot hold consts; guarded by a test)
	CreatedAt time.Time
}

// TableName is the outbox table.
func (OutboxTable) TableName() string { return "outbox_events" }
