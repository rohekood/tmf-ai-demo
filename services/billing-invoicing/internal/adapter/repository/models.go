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
	// PaidMinor is what later payments paid of the bill (its 'bill' allocations).
	PaidMinor int64
	// CarriedCreditMinor is the credit balance of earlier bills this bill takes over; CarriedToBillID
	// is the later bill that took over this bill's own credit balance.
	CarriedCreditMinor int64
	CarriedToBillID    *string `gorm:"type:uuid"`
	State              string
	BillDate           time.Time
}

// TableName is the table of the model.
func (BillModel) TableName() string { return "bills" }

// LineModel is the bill_lines row.
type LineModel struct {
	ID       string `gorm:"primaryKey;type:uuid"`
	BillID   string `gorm:"type:uuid"`
	Position int
	// ChargeID and CreditNoteID are NULL for a credit line and a charge line respectively.
	ChargeID     *string `gorm:"type:uuid"`
	CreditNoteID *string `gorm:"type:uuid"`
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
		PrepaidMinor: b.Prepaid, PaidMinor: b.Paid, CarriedCreditMinor: b.CarriedCredit, State: b.State, BillDate: b.BillDate,
	}
}

// nullable is nil for an empty id: the column is NULL, not an invalid uuid.
func nullable(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

func lineModels(b domain.Bill, newID func() string) []LineModel {
	out := make([]LineModel, len(b.Lines))
	for i, l := range b.Lines {
		out[i] = LineModel{
			ID: newID(), BillID: b.ID, Position: i, ChargeID: nullable(l.ChargeID), CreditNoteID: nullable(l.CreditNoteID), Type: l.Type, Description: l.Description,
			OrderID: l.OrderID, ItemID: l.ItemID, OfferingID: l.OfferingID, Quantity: l.Quantity, NetMinor: l.Net,
			TaxRate: l.TaxRate, TaxMinor: l.Tax, GrossMinor: l.Gross, PrepaidMinor: l.Prepaid, RatedAt: l.RatedAt,
		}
	}
	return out
}

func (m LineModel) toDomain() domain.Line {
	l := domain.Line{
		Type: m.Type, Description: m.Description, OrderID: m.OrderID, ItemID: m.ItemID,
		OfferingID: m.OfferingID, Quantity: m.Quantity, Net: m.NetMinor, TaxRate: m.TaxRate, Tax: m.TaxMinor,
		Gross: m.GrossMinor, Prepaid: m.PrepaidMinor, RatedAt: m.RatedAt.UTC(),
	}
	if m.ChargeID != nil {
		l.ChargeID = *m.ChargeID
	}
	if m.CreditNoteID != nil {
		l.CreditNoteID = *m.CreditNoteID
	}
	return l
}

func (m BillModel) toDomain(lines []domain.Line) domain.Bill {
	b := domain.Bill{
		ID: m.ID, BillingAccountID: m.BillingAccountID, Period: m.Period, PeriodStart: m.PeriodStart.UTC(),
		PeriodEnd: m.PeriodEnd.UTC(), Currency: m.Currency, Net: m.NetMinor, Tax: m.TaxMinor, Gross: m.GrossMinor, Prepaid: m.PrepaidMinor, Paid: m.PaidMinor,
		CarriedCredit: m.CarriedCreditMinor, State: m.State, BillDate: m.BillDate.UTC(), Lines: lines,
	}
	if m.CarriedToBillID != nil {
		b.CarriedTo = *m.CarriedToBillID
	}
	return b
}

// TerminatedItemModel is the terminated_items row.
type TerminatedItemModel struct {
	BillingAccountID   string `gorm:"primaryKey"`
	OrderID            string `gorm:"primaryKey"`
	ItemKey            string `gorm:"primaryKey"`
	TerminatedAt       time.Time
	TerminationOrderID string
	CreditSettledAt    *time.Time
}

// TableName is the table of the model.
func (TerminatedItemModel) TableName() string { return "terminated_items" }

// CreditNoteModel is the credit_notes row. OriginalBillID is not a column: it is read with the row,
// the bill whose line carries the credited charge (empty while that charge is on no bill).
type CreditNoteModel struct {
	ID                 string `gorm:"primaryKey;type:uuid"`
	BillingAccountID   string
	ChargeID           string `gorm:"type:uuid"`
	OrderID            string
	ItemID             string
	OfferingID         string
	TerminationOrderID string
	Description        string
	Currency           string
	TerminatedAt       time.Time
	PeriodStart        time.Time
	PeriodEnd          time.Time
	DaysInPeriod       int
	UnusedDays         int
	TaxRate            string
	NetMinor           int64
	TaxMinor           int64
	GrossMinor         int64
	ChargeGrossMinor   int64
	State              string
	AppliedBillID      *string `gorm:"type:uuid"`
	IssuedAt           time.Time
	OriginalBillID     *string `gorm:"->;-:migration"`
}

// TableName is the table of the model.
func (CreditNoteModel) TableName() string { return "credit_notes" }

func creditNoteModel(c domain.CreditNote) CreditNoteModel {
	return CreditNoteModel{
		ID: c.ID, BillingAccountID: c.BillingAccountID, ChargeID: c.ChargeID, OrderID: c.OrderID, ItemID: c.ItemID,
		OfferingID: c.OfferingID, TerminationOrderID: c.TerminationOrderID, Description: c.Description, Currency: c.Currency,
		TerminatedAt: c.TerminatedAt, PeriodStart: c.PeriodStart, PeriodEnd: c.PeriodEnd, DaysInPeriod: c.DaysInPeriod,
		UnusedDays: c.UnusedDays, TaxRate: c.TaxRate, NetMinor: c.Net, TaxMinor: c.Tax, GrossMinor: c.Gross,
		ChargeGrossMinor: c.ChargeGross, State: c.State, IssuedAt: c.IssuedAt,
	}
}

func (m CreditNoteModel) toDomain() domain.CreditNote {
	c := domain.CreditNote{
		ID: m.ID, BillingAccountID: m.BillingAccountID, ChargeID: m.ChargeID, OrderID: m.OrderID, ItemID: m.ItemID,
		OfferingID: m.OfferingID, TerminationOrderID: m.TerminationOrderID, Description: m.Description, Currency: m.Currency,
		TerminatedAt: m.TerminatedAt.UTC(), PeriodStart: m.PeriodStart.UTC(), PeriodEnd: m.PeriodEnd.UTC(),
		DaysInPeriod: m.DaysInPeriod, UnusedDays: m.UnusedDays, TaxRate: m.TaxRate, Net: m.NetMinor, Tax: m.TaxMinor,
		Gross: m.GrossMinor, ChargeGross: m.ChargeGrossMinor, State: m.State, IssuedAt: m.IssuedAt.UTC(),
	}
	if m.AppliedBillID != nil {
		c.AppliedBillID = *m.AppliedBillID
	}
	if m.OriginalBillID != nil {
		c.OriginalBillID = *m.OriginalBillID
	}
	return c
}

// OrderSagaModel is the order_sagas row: the checkout saga that paid for an order.
type OrderSagaModel struct {
	OrderID          string `gorm:"primaryKey"`
	BillingAccountID string
	SagaID           string
}

// TableName is the table of the model.
func (OrderSagaModel) TableName() string { return "order_sagas" }

// AllocationModel is the payment_allocations row.
type AllocationModel struct {
	PaymentID        string `gorm:"primaryKey;type:uuid"`
	BillID           string `gorm:"primaryKey;type:uuid"`
	BillingAccountID string
	Kind             string
	OrderID          string
	AmountMinor      int64
	RoundingMinor    int64
	AllocatedAt      time.Time
	ReversedAt       *time.Time
	ReversedStatus   *string
}

// TableName is the table of the model.
func (AllocationModel) TableName() string { return "payment_allocations" }

func allocationModel(a domain.Allocation, billingAccountID string) AllocationModel {
	return AllocationModel{
		PaymentID: a.PaymentID, BillID: a.BillID, BillingAccountID: billingAccountID, Kind: a.Kind, OrderID: a.OrderID,
		AmountMinor: a.Amount, RoundingMinor: a.Rounding, AllocatedAt: a.AllocatedAt,
	}
}

func (m AllocationModel) toDomain() domain.Allocation {
	a := domain.Allocation{
		PaymentID: m.PaymentID, BillID: m.BillID, Kind: m.Kind, OrderID: m.OrderID, Amount: m.AmountMinor,
		Rounding: m.RoundingMinor, AllocatedAt: m.AllocatedAt.UTC(),
	}
	if m.ReversedAt != nil {
		a.ReversedAt, a.ReversedStatus = m.ReversedAt.UTC(), *m.ReversedStatus
	}
	return a
}

// CollectionModel is the bill_collections row.
type CollectionModel struct {
	BillID           string `gorm:"primaryKey;type:uuid"`
	BillingAccountID string
	State            string
	AmountMinor      *int64
	Currency         *string
	Attempts         int
	NextAttemptAt    time.Time
	ClaimedUntil     *time.Time
	PaymentID        *string `gorm:"type:uuid"`
	FailureReason    string
	LastError        string
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// TableName is the table of the model.
func (CollectionModel) TableName() string { return "bill_collections" }

func (m CollectionModel) toDomain() domain.Collection {
	c := domain.Collection{
		BillID: m.BillID, BillingAccountID: m.BillingAccountID, State: m.State, Attempts: m.Attempts,
		FailureReason: m.FailureReason, LastError: m.LastError, NextAttemptAt: m.NextAttemptAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}
	if m.AmountMinor != nil {
		c.Amount = *m.AmountMinor
	}
	if m.Currency != nil {
		c.Currency = *m.Currency
	}
	if m.PaymentID != nil {
		c.PaymentID = *m.PaymentID
	}
	return c
}
