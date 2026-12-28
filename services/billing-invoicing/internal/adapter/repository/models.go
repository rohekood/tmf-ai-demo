package repository

import (
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// BillModel is the bills row.
type BillModel struct {
	ID               string `gorm:"primaryKey;type:uuid"`
	BillingAccountID string
	Period           string
	PeriodStart      time.Time
	PeriodEnd        time.Time
	Currency         string
	NetMinor         int64
	TaxMinor         int64
	GrossMinor       int64
	PrepaidMinor     int64
	State            string
	BillDate         time.Time
}

// TableName is the table of the model.
func (BillModel) TableName() string { return "bills" }

// LineModel is the bill_lines row.
type LineModel struct {
	ID           string `gorm:"primaryKey;type:uuid"`
	BillID       string `gorm:"type:uuid"`
	Position     int
	ChargeID     string `gorm:"type:uuid"`
	Type         string
	Description  string
	OrderID      string
	ItemID       string
	OfferingID   string
	Quantity     int64
	NetMinor     int64
	TaxRate      string
	TaxMinor     int64
	GrossMinor   int64
	PrepaidMinor int64
	RatedAt      time.Time
}

// TableName is the table of the model.
func (LineModel) TableName() string { return "bill_lines" }

func billModel(b domain.Bill) BillModel {
	return BillModel{
		ID: b.ID, BillingAccountID: b.BillingAccountID, Period: b.Period, PeriodStart: b.PeriodStart,
		PeriodEnd: b.PeriodEnd, Currency: b.Currency, NetMinor: b.Net, TaxMinor: b.Tax, GrossMinor: b.Gross,
		PrepaidMinor: b.Prepaid, State: b.State, BillDate: b.BillDate,
	}
}

func lineModels(b domain.Bill, newID func() string) []LineModel {
	out := make([]LineModel, len(b.Lines))
	for i, l := range b.Lines {
		out[i] = LineModel{
			ID: newID(), BillID: b.ID, Position: i, ChargeID: l.ChargeID, Type: l.Type, Description: l.Description,
			OrderID: l.OrderID, ItemID: l.ItemID, OfferingID: l.OfferingID, Quantity: l.Quantity, NetMinor: l.Net,
			TaxRate: l.TaxRate, TaxMinor: l.Tax, GrossMinor: l.Gross, PrepaidMinor: l.Prepaid, RatedAt: l.RatedAt,
		}
	}
	return out
}

func (m LineModel) toDomain() domain.Line {
	return domain.Line{
		ChargeID: m.ChargeID, Type: m.Type, Description: m.Description, OrderID: m.OrderID, ItemID: m.ItemID,
		OfferingID: m.OfferingID, Quantity: m.Quantity, Net: m.NetMinor, TaxRate: m.TaxRate, Tax: m.TaxMinor,
		Gross: m.GrossMinor, Prepaid: m.PrepaidMinor, RatedAt: m.RatedAt.UTC(),
	}
}

func (m BillModel) toDomain(lines []domain.Line) domain.Bill {
	return domain.Bill{
		ID: m.ID, BillingAccountID: m.BillingAccountID, Period: m.Period, PeriodStart: m.PeriodStart.UTC(),
		PeriodEnd: m.PeriodEnd.UTC(), Currency: m.Currency, Net: m.NetMinor, Tax: m.TaxMinor, Gross: m.GrossMinor, Prepaid: m.PrepaidMinor,
		State: m.State, BillDate: m.BillDate.UTC(), Lines: lines,
	}
}

// TerminatedItemModel is the terminated_items row.
type TerminatedItemModel struct {
	BillingAccountID   string `gorm:"primaryKey"`
	OrderID            string `gorm:"primaryKey"`
	ItemKey            string `gorm:"primaryKey"`
	TerminatedAt       time.Time
	TerminationOrderID string
}

// TableName is the table of the model.
func (TerminatedItemModel) TableName() string { return "terminated_items" }
