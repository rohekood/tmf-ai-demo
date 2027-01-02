package repository

import "time"

// DAOs mirror the tables; the domain structs carry no persistence tags.

// PriceLookupTable is the price replica.
type PriceLookupTable struct {
	ID       string  `gorm:"primaryKey;type:uuid"` // offering id
	Amount   float64 `gorm:"type:decimal(10,2);not null"`
	Currency string  `gorm:"type:char(3);not null"`
	// TaxCategory is the catalog's tax category of the price; empty when it names none.
	TaxCategory string `gorm:"not null;default:''"`
	// OneTimeAmount, OneTimeCurrency and OneTimeTaxCategory are the offering's one-time fee; the
	// amount and currency are NULL when it has none.
	OneTimeAmount      *float64 `gorm:"type:decimal(10,2)"`
	OneTimeCurrency    *string  `gorm:"type:char(3)"`
	OneTimeTaxCategory string   `gorm:"not null;default:''"`
	UpdatedAt          time.Time
	// SourceUpdatedAt is the producer's timestamp of the state the row holds (orders writes).
	SourceUpdatedAt time.Time `gorm:"not null"`
	// Active is false for a tombstone: the offering has no price (any more).
	Active bool `gorm:"not null"`
}

// TableName is the table of the price replica.
func (PriceLookupTable) TableName() string { return "price_lookup" }

// CustomerTierTable is the customer-tier replica.
type CustomerTierTable struct {
	ID   string `gorm:"primaryKey;type:uuid"` // customer id
	Tier string `gorm:"not null"`
	// Country is the country of the customer's postal address: the tax region ('' when none).
	Country   string `gorm:"not null"`
	UpdatedAt time.Time
	// SourceUpdatedAt is the producer's timestamp of the state the row holds (orders writes).
	SourceUpdatedAt time.Time `gorm:"not null"`
}

// TableName is the table of the customer-tier replica.
func (CustomerTierTable) TableName() string { return "customer_tiers" }

// PendingCartTable is a cart waiting for a replica row to be priced.
type PendingCartTable struct {
	CartID     string `gorm:"primaryKey;type:uuid"`
	CustomerID string `gorm:"type:uuid;not null"`
	Version    int    `gorm:"not null"`
	Items      []byte `gorm:"type:jsonb;not null"` // [pendingItem]
	UpdatedAt  time.Time
}

// TableName is the table of pending carts.
func (PendingCartTable) TableName() string { return "pending_carts" }

// OutboxTable is the transactional outbox.
type OutboxTable struct {
	ID        string `gorm:"primaryKey;type:uuid"`
	Topic     string `gorm:"not null"`
	Payload   []byte `gorm:"type:jsonb;not null"`
	Status    string `gorm:"default:'PENDING'"` // must equal domain.OutboxStatusPending (tags cannot hold consts; guarded by a test)
	CreatedAt time.Time
	// Headers is the JSON object of identity/correlation keys the relay re-attaches (see
	// outboxHeaders); NULL when the message carried none. Never an Authorization.
	Headers []byte `gorm:"type:jsonb"`
}

// TableName is the outbox table.
func (OutboxTable) TableName() string { return "outbox_events" }

// CampaignTable is the campaign replica.
type CampaignTable struct {
	ID          string  `gorm:"primaryKey;type:uuid"`
	Name        string  `gorm:"not null"`
	Percent     float64 `gorm:"type:decimal(5,2);not null"`
	OfferingIDs []byte  `gorm:"type:jsonb;not null"` // [offering id]; empty = every offering
	ValidFrom   *time.Time
	ValidTo     *time.Time
	UpdatedAt   time.Time
	// SourceUpdatedAt is the producer's timestamp of the state the row holds (orders writes).
	SourceUpdatedAt time.Time `gorm:"not null"`
	// Active is false for a tombstone: the campaign was deleted.
	Active bool `gorm:"not null"`
}

// TableName is the table of the campaign replica.
func (CampaignTable) TableName() string { return "campaigns" }

// UsagePricesTable is the usage price replica: the whole set of an offering in one row.
type UsagePricesTable struct {
	OfferingID string `gorm:"primaryKey;type:uuid"`
	Prices     []byte `gorm:"type:jsonb;not null"` // [usagePriceJSON]
	UpdatedAt  time.Time
	// SourceUpdatedAt is the producer's timestamp of the state the row holds (orders writes).
	SourceUpdatedAt time.Time `gorm:"not null"`
	// Active is false for a tombstone: the offering was deleted.
	Active bool `gorm:"not null"`
}

// TableName is the table of the usage price replica.
func (UsagePricesTable) TableName() string { return "usage_prices" }
