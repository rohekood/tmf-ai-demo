package repository

import (
	"strings"
	"time"
	"tmf/services/shopping-cart/internal/core/domain"
)

// DAO Definitions
type CartTable struct {
	ID                 string  `gorm:"primaryKey;type:uuid"`
	CustomerID         *string `gorm:"type:uuid"`
	Status             string  `gorm:"not null"`
	Version            int     `gorm:"not null;default:1"`
	TotalPriceAmount   float64 `gorm:"type:decimal(10,2)"`
	TotalNetAmount     float64 `gorm:"type:decimal(10,2);not null"`
	TotalTaxAmount     float64 `gorm:"type:decimal(10,2);not null"`
	TaxRate            float64 `gorm:"type:decimal(7,4);not null"`
	TotalPriceCurrency string  `gorm:"type:char(3)"`
	// The one-time fee total (migration 000005); 0 = no fee.
	OneTimeAmount    float64 `gorm:"column:total_one_time_amount;type:decimal(10,2);not null"`
	OneTimeNetAmount float64 `gorm:"column:total_one_time_net_amount;type:decimal(10,2);not null"`
	OneTimeTaxAmount float64 `gorm:"column:total_one_time_tax_amount;type:decimal(10,2);not null"`
	OneTimeTaxRate   float64 `gorm:"column:one_time_tax_rate;type:decimal(7,4);not null"`
	ValidForEnd      time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
	Items            []CartItemTable `gorm:"foreignKey:CartID"`
}

func (CartTable) TableName() string {
	return "carts"
}

type CartItemTable struct {
	ID            string            `gorm:"primaryKey;type:uuid"`
	CartID        string            `gorm:"not null;type:uuid"`
	OfferingID    string            `gorm:"not null;type:uuid"`
	Quantity      int               `gorm:"not null"`
	ProductConfig map[string]string `gorm:"serializer:json"`
	UnitAmount    float64           `gorm:"type:decimal(10,2)"`
	Currency      string            `gorm:"type:char(3)"`
	// The VAT rate of the recurring unit price (migration 000006); NULL = unknown.
	TaxRate *float64 `gorm:"type:decimal(7,4)"`
	// The item's one-time fee (migration 000005); 0 = no fee.
	OneTimeUnitAmount float64 `gorm:"type:decimal(10,2);not null"`
	OneTimeTaxRate    float64 `gorm:"type:decimal(7,4);not null"`
	OneTimeNetAmount  float64 `gorm:"type:decimal(10,2);not null"`
	OneTimeTaxAmount  float64 `gorm:"type:decimal(10,2);not null"`
	// The priceAlteration list of the recurring price (migration 000011); NULL = none.
	PriceAlterations []domain.PriceAlteration `gorm:"type:jsonb;serializer:json"`
	CreatedAt        time.Time
}

func (CartItemTable) TableName() string {
	return "cart_items"
}

type OutboxTable struct {
	ID        string `gorm:"primaryKey;type:uuid"`
	Topic     string `gorm:"not null"`
	Payload   []byte `gorm:"type:jsonb;not null"`
	Status    string `gorm:"default:'PENDING'"` // must equal domain.OutboxStatusPending (tags cannot hold consts; guarded by a test)
	CreatedAt time.Time
	// Headers is the JSON object of identity/correlation keys the relay re-attaches (see
	// outboxHeaders); NULL when the request carried none. Never an Authorization.
	Headers []byte `gorm:"type:jsonb"`
}

func (OutboxTable) TableName() string {
	return "outbox_events"
}

type ProductPriceTable struct {
	ID         string  `gorm:"primaryKey;type:uuid"`
	UnitAmount float64 `gorm:"type:decimal(10,2)"`
	Currency   string  `gorm:"type:char(3)"`
	UpdatedAt  time.Time
}

func (ProductPriceTable) TableName() string {
	return "product_prices"
}

// Mappers

func toDomainCart(t *CartTable) *domain.Cart {
	items := make([]domain.CartItem, len(t.Items))
	for i, item := range t.Items {
		items[i] = domain.CartItem{
			ID:            item.ID,
			CartID:        item.CartID,
			OfferingID:    item.OfferingID,
			Quantity:      item.Quantity,
			ProductConfig: item.ProductConfig,
			UnitAmount:    item.UnitAmount,
			Currency:      strings.TrimSpace(item.Currency),
			TaxRate:       item.TaxRate,

			OneTimeUnitAmount: item.OneTimeUnitAmount,
			OneTimeTaxRate:    item.OneTimeTaxRate,
			OneTimeNetAmount:  item.OneTimeNetAmount,
			OneTimeTaxAmount:  item.OneTimeTaxAmount,
			PriceAlterations:  item.PriceAlterations,
		}
	}
	return &domain.Cart{
		ID: t.ID,
		CustomerID: func() string {
			if t.CustomerID == nil {
				return ""
			}
			return *t.CustomerID
		}(),
		Status:           t.Status,
		Version:          t.Version,
		TotalPriceAmount: t.TotalPriceAmount,
		TotalNetAmount:   t.TotalNetAmount,
		TotalTaxAmount:   t.TotalTaxAmount,
		TaxRate:          t.TaxRate,
		OneTimeAmount:    t.OneTimeAmount,
		OneTimeNetAmount: t.OneTimeNetAmount,
		OneTimeTaxAmount: t.OneTimeTaxAmount,
		OneTimeTaxRate:   t.OneTimeTaxRate,
		// CHAR(3) pads an unpriced cart's '' to '   '; no reader wants the padding.
		TotalPriceCurrency: strings.TrimSpace(t.TotalPriceCurrency),
		ValidForEnd:        t.ValidForEnd,
		Items:              items,
	}
}

func toDAOCart(d *domain.Cart) *CartTable {
	items := make([]CartItemTable, len(d.Items))
	for i, item := range d.Items {
		items[i] = CartItemTable{
			ID:            item.ID,
			CartID:        item.CartID,
			OfferingID:    item.OfferingID,
			Quantity:      item.Quantity,
			ProductConfig: item.ProductConfig,
			UnitAmount:    item.UnitAmount,
			Currency:      item.Currency,
			TaxRate:       item.TaxRate,

			OneTimeUnitAmount: item.OneTimeUnitAmount,
			OneTimeTaxRate:    item.OneTimeTaxRate,
			OneTimeNetAmount:  item.OneTimeNetAmount,
			OneTimeTaxAmount:  item.OneTimeTaxAmount,
			PriceAlterations:  item.PriceAlterations,
		}
	}

	var custID *string
	if d.CustomerID != "" {
		val := d.CustomerID
		custID = &val
	}

	return &CartTable{
		ID:                 d.ID,
		CustomerID:         custID,
		Status:             d.Status,
		Version:            d.Version,
		TotalPriceAmount:   d.TotalPriceAmount,
		TotalNetAmount:     d.TotalNetAmount,
		TotalTaxAmount:     d.TotalTaxAmount,
		TaxRate:            d.TaxRate,
		TotalPriceCurrency: d.TotalPriceCurrency,
		OneTimeAmount:      d.OneTimeAmount,
		OneTimeNetAmount:   d.OneTimeNetAmount,
		OneTimeTaxAmount:   d.OneTimeTaxAmount,
		OneTimeTaxRate:     d.OneTimeTaxRate,
		ValidForEnd:        d.ValidForEnd,
		Items:              items,
	}
}

func toDAOOutbox(events []domain.OutboxEvent, headers []byte) []OutboxTable {
	tables := make([]OutboxTable, len(events))
	for i, e := range events {
		tables[i] = OutboxTable{
			ID:        e.ID,
			Topic:     e.Topic,
			Payload:   e.Payload,
			Status:    e.Status,
			CreatedAt: e.CreatedAt,
			Headers:   headers,
		}
	}
	return tables
}

func toDAOPrice(p *domain.ProductPrice) ProductPriceTable {
	return ProductPriceTable{
		ID:         p.ID,
		UnitAmount: p.UnitAmount,
		Currency:   p.Currency,
		UpdatedAt:  p.UpdatedAt,
	}
}

func toDomainPrice(t *ProductPriceTable) *domain.ProductPrice {
	return &domain.ProductPrice{
		ID:         t.ID,
		UnitAmount: t.UnitAmount,
		Currency:   t.Currency,
		UpdatedAt:  t.UpdatedAt,
	}
}
