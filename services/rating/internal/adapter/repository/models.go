package repository

import (
	"time"

	"tmf/services/rating/internal/core/domain"
)

// ChargeModel is the charges row.
type ChargeModel struct {
	ID         string `gorm:"primaryKey;type:uuid"`
	CustomerID string
	OrderID    *string `gorm:"type:uuid"`
	ItemKey    *string
	OfferingID string
	Type       string
	Quantity   int64
	UnitMinor  int64
	NetMinor   int64
	TaxRate    string
	TaxMinor   int64
	GrossMinor int64
	Currency   string
	Billed     bool
	RatedAt    time.Time
	UsageID    *string
	UsageType  *string
	UsageDate  *time.Time
}

// TableName is the table of the model.
func (ChargeModel) TableName() string { return "charges" }

func chargeModel(c domain.Charge) ChargeModel {
	return ChargeModel{
		ID: c.ID, CustomerID: c.CustomerID, OrderID: nilIfEmpty(c.OrderID), ItemKey: nilIfEmpty(c.ItemKey), OfferingID: c.OfferingID,
		Type: c.Type, Quantity: c.Quantity, UnitMinor: c.UnitAmount, NetMinor: c.Net, TaxRate: c.TaxRate,
		TaxMinor: c.Tax, GrossMinor: c.Gross, Currency: c.Currency, Billed: c.Billed, RatedAt: c.RatedAt,
		UsageID: nilIfEmpty(c.UsageID), UsageType: nilIfEmpty(c.UsageType), UsageDate: nilIfZero(c.UsageDate),
	}
}

func (m ChargeModel) toDomain() domain.Charge {
	c := domain.Charge{
		ID: m.ID, CustomerID: m.CustomerID, OrderID: deref(m.OrderID), ItemKey: deref(m.ItemKey), OfferingID: m.OfferingID,
		Type: m.Type, Quantity: m.Quantity, UnitAmount: m.UnitMinor, Net: m.NetMinor, TaxRate: m.TaxRate,
		Tax: m.TaxMinor, Gross: m.GrossMinor, Currency: m.Currency, Billed: m.Billed, RatedAt: m.RatedAt.UTC(),
		UsageID: deref(m.UsageID), UsageType: deref(m.UsageType),
	}
	if m.UsageDate != nil {
		c.UsageDate = m.UsageDate.UTC()
	}
	return c
}

// nilIfEmpty is the column value of an optional text: NULL when empty.
func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func nilIfZero(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	t = t.UTC()
	return &t
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
