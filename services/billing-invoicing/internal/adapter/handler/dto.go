package handler

import (
	"encoding/json"
	"strconv"
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
)

type ref struct {
	ID           string `json:"id"`
	Href         string `json:"href,omitempty"`
	ReferredType string `json:"@referredType"`
}

// money is a TMF Money: the amount as a decimal number (never a float) in its currency.
type money struct {
	Unit  string      `json:"unit"`
	Value json.Number `json:"value"`
}

type tax struct {
	TaxCategory string      `json:"taxCategory"`
	TaxRate     json.Number `json:"taxRate"`
	TaxAmount   money       `json:"taxAmount"`
	// TaxableAmount is the net amount the rate was applied to (an addition to TMF678's TaxItem).
	TaxableAmount money `json:"taxableAmount"`
}

type period struct {
	StartDateTime string `json:"startDateTime"`
	EndDateTime   string `json:"endDateTime"`
}

type characteristic struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

type lineTax struct {
	TaxRate   json.Number `json:"taxRate"`
	TaxAmount money       `json:"taxAmount"`
}

// lineDTO is a line of a bill: the TMF678 AppliedCustomerBillingRate Rating recorded, billed. Its id
// is the id of the charge in Rating. type is recurring or oneTime (the install fee, a separate line),
// or credit: a negative line that applies a credit note, whose id is then the credit note's.
type lineDTO struct {
	ID                string    `json:"id"`
	Type              string    `json:"type"`
	Date              string    `json:"date"`
	IsBilled          bool      `json:"isBilled"`
	Description       string    `json:"description"`
	TaxExcludedAmount money     `json:"taxExcludedAmount"`
	TaxIncludedAmount money     `json:"taxIncludedAmount"`
	AppliedTax        []lineTax `json:"appliedTax"`
	// PaidAtCheckoutAmount is the part of the gross checkout already collected (an addition to
	// TMF678): the whole gross of a recurring line, zero for the one-time fee.
	PaidAtCheckoutAmount money            `json:"paidAtCheckoutAmount"`
	Bill                 ref              `json:"bill"`
	Characteristic       []characteristic `json:"characteristic"`
	AtType               string           `json:"@type"`
}

// billDTO is a TMF678 CustomerBill. billingAccount.id is the id Rating uses for the account (the
// customer id).
type billDTO struct {
	ID       string `json:"id"`
	Href     string `json:"href"`
	BillDate string `json:"billDate"`
	// PaymentDueDate is the date the bill has to be paid by: the bill date plus the payment terms
	// of the dunning policy (TMF678 paymentDueDate). A bill owing money past it (and the grace) is
	// overdue, see Dunning.
	PaymentDueDate    string `json:"paymentDueDate"`
	LastUpdate        string `json:"lastUpdate"`
	Category          string `json:"category"`
	State             string `json:"state"`
	BillingPeriod     period `json:"billingPeriod"`
	AmountDue         money  `json:"amountDue"`
	RemainingAmount   money  `json:"remainingAmount"`
	TaxExcludedAmount money  `json:"taxExcludedAmount"`
	TaxIncludedAmount money  `json:"taxIncludedAmount"`
	// PaidAtCheckoutAmount is the part of taxIncludedAmount checkout already collected (an
	// addition to TMF678); amountDue and remainingAmount are the rest.
	PaidAtCheckoutAmount money `json:"paidAtCheckoutAmount"`
	// PaidAmount is what later payments (that named this bill) paid of it, already taken off
	// amountDue (an addition to TMF678). Payment lists every payment allocated to the bill
	// (TMF678 CustomerBill.payment, extended with the allocation).
	PaidAmount money        `json:"paidAmount"`
	Payment    []paymentRef `json:"payment"`
	// CarriedCreditAmount is the credit balance of earlier bills this bill took over (account
	// credit), already taken off amountDue. CreditBalance is what this bill owes the customer (the
	// negated amountDue when negative, else zero): it stays on the account and offsets the next
	// bill. CarriedFrom are the bills whose balance this one took over, CarriedTo the later bill
	// that took over this bill's balance (absent while it is open). Additions to TMF678.
	CarriedCreditAmount money `json:"carriedCreditAmount"`
	CreditBalance       money `json:"creditBalance"`
	CarriedFrom         []ref `json:"carriedFrom"`
	CarriedTo           *ref  `json:"carriedTo,omitempty"`
	// Collection is how the charge of the bill went (an addition to TMF678); absent for a bill read
	// without it.
	Collection *collectionDTO `json:"collection,omitempty"`
	// Dunning says the bill is overdue (an addition to TMF678, which has no overdue state: its
	// state values say what was paid, and lateness is paymentDueDate against remainingAmount);
	// absent for a bill that never was.
	Dunning                    *dunningDTO `json:"dunning,omitempty"`
	TaxItem                    []tax       `json:"taxItem"`
	BillingAccount             ref         `json:"billingAccount"`
	AppliedCustomerBillingRate []lineDTO   `json:"appliedCustomerBillingRate"`
	AtType                     string      `json:"@type"`
}

// collectionDTO is the collection of a bill through Account Payment: state is pending (not yet
// charged, or waiting to retry), collecting, charged, collected (charged and allocated), failed (a
// definite refusal, failureReason says why, or the retries ran out), notDue (nothing was due) or
// skipped (nothing was charged and nothing will be, and it is no failure: a bill made before collection
// existed, or one the customer has not agreed to have charged automatically: failureReason is then
// predatesCollection, noConsent, consentWithdrawn or consentAfterBill). amount is what was asked of the gateway, absent
// before the first attempt; payment is the captured payment.
type collectionDTO struct {
	State         string `json:"state"`
	Attempts      int    `json:"attempts"`
	Amount        *money `json:"amount,omitempty"`
	Payment       *ref   `json:"payment,omitempty"`
	FailureReason string `json:"failureReason,omitempty"`
	LastUpdate    string `json:"lastUpdate"`
}

// dunningDTO is the overdue record of a bill: state is overdue (the bill owes money past its due date
// plus grace; overdueSince is when that began) or resolved (it owes nothing any more; resolvedAt
// says when). remindersSent counts the payment reminders published, suspensionRequestedAt is when
// Billing asked for the customer's service to be suspended (absent until then).
type dunningDTO struct {
	State                 string `json:"state"`
	OverdueSince          string `json:"overdueSince"`
	RemindersSent         int    `json:"remindersSent"`
	LastReminderAt        string `json:"lastReminderAt,omitempty"`
	SuspensionRequestedAt string `json:"suspensionRequestedAt,omitempty"`
	ResolvedAt            string `json:"resolvedAt,omitempty"`
}

// rfc3339 formats t, or "" for the zero time.
func rfc3339(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.Format(time.RFC3339)
}

func fromDunning(d *domain.DunningRecord) *dunningDTO {
	if d == nil {
		return nil
	}
	return &dunningDTO{
		State: d.State, OverdueSince: d.OverdueAt.Format(time.RFC3339), RemindersSent: d.RemindersSent,
		LastReminderAt: rfc3339(d.LastReminderAt), SuspensionRequestedAt: rfc3339(d.SuspensionRequestedAt), ResolvedAt: rfc3339(d.ResolvedAt),
	}
}

func fromCollection(c *domain.Collection, currency string) *collectionDTO {
	if c == nil {
		return nil
	}
	out := &collectionDTO{State: c.State, Attempts: c.Attempts, FailureReason: c.FailureReason, LastUpdate: c.UpdatedAt.Format(time.RFC3339)}
	if c.Amount > 0 {
		m := decimal(c.Amount, currency)
		out.Amount = &m
	}
	if c.PaymentID != "" {
		out.Payment = &ref{ID: c.PaymentID, Href: PaymentPath + "/" + c.PaymentID, ReferredType: "Payment"}
	}
	return out
}

// paymentRef is a payment allocated to a bill (TMF678 PaymentRef, extended): Kind is checkout (the
// payment of an order's first period) or bill (a later payment that named the bill), the amounts are
// what the allocation took off the bill, and RoundingAmount the cent difference a checkout
// allocation absorbed (positive: the bill treats the lines as paid in full though the payment was
// that much short; negative: that much of the payment is not credited).
type paymentRef struct {
	ID              string `json:"id"`
	Href            string `json:"href"`
	ReferredType    string `json:"@referredType"`
	Kind            string `json:"kind"`
	OrderID         string `json:"orderId,omitempty"`
	AllocatedAmount money  `json:"allocatedAmount"`
	RoundingAmount  money  `json:"roundingAmount"`
	AllocatedAt     string `json:"allocatedAt"`
}

func fromAllocation(a domain.Allocation, currency string) paymentRef {
	return paymentRef{
		ID: a.PaymentID, Href: PaymentPath + "/" + a.PaymentID, ReferredType: "Payment", Kind: a.Kind, OrderID: a.OrderID,
		AllocatedAmount: decimal(a.Amount, currency), RoundingAmount: decimal(a.Rounding, currency),
		AllocatedAt: a.AllocatedAt.Format(time.RFC3339),
	}
}

type heldDTO struct {
	ID     string `json:"id"`
	Reason string `json:"reason"`
}

// billRunDTO is the answer of a bill run: what it did, the bills of the period and the charges it
// held back (a charge whose VAT rate is unknown is never billed on a guess).
type billRunDTO struct {
	BillingAccount ref       `json:"billingAccount"`
	Period         string    `json:"period"`
	State          string    `json:"state"`
	CustomerBill   []billDTO `json:"customerBill"`
	HeldCharge     []heldDTO `json:"heldCharge"`
	// WrittenOff lists the cents the bills wrote off because a checkout payment was a few cents
	// short of the lines it paid (rounding): the bill treats those lines as paid in full.
	WrittenOff []writeOffDTO `json:"writtenOff"`
	AtType     string        `json:"@type"`
}

type writeOffDTO struct {
	Bill    ref    `json:"bill"`
	Payment ref    `json:"payment"`
	OrderID string `json:"orderId"`
	Amount  money  `json:"amount"`
}

// decimal formats an amount in cents as a decimal with two fraction digits (negative for a credit).
func decimal(minor int64, currency string) money {
	return money{Unit: currency, Value: json.Number(domain.FormatMinor(minor))}
}

func fromBill(b domain.Bill, p domain.DunningPolicy) billDTO {
	lines := make([]lineDTO, len(b.Lines))
	for i, l := range b.Lines {
		id := l.ChargeID
		if l.CreditNoteID != "" {
			id = l.CreditNoteID
		}
		lines[i] = lineDTO{
			ID: id, Type: l.Type, Date: l.RatedAt.Format(time.RFC3339), IsBilled: true, Description: l.Description,
			TaxExcludedAmount:    decimal(l.Net, b.Currency),
			TaxIncludedAmount:    decimal(l.Gross, b.Currency),
			PaidAtCheckoutAmount: decimal(l.Prepaid, b.Currency),
			AppliedTax:           []lineTax{{TaxRate: json.Number(l.TaxRate), TaxAmount: decimal(l.Tax, b.Currency)}},
			Bill:                 ref{ID: b.ID, Href: BillPath + "/" + b.ID, ReferredType: "CustomerBill"},
			Characteristic: []characteristic{
				{Name: "orderId", Value: l.OrderID},
				{Name: "itemId", Value: l.ItemID},
				{Name: "offeringId", Value: l.OfferingID},
				{Name: "quantity", Value: strconv.FormatInt(l.Quantity, 10)},
			},
			AtType: "AppliedCustomerBillingRate",
		}
	}
	items := b.TaxItems()
	taxItems := make([]tax, len(items))
	for i, ti := range items {
		taxItems[i] = tax{TaxCategory: "VAT", TaxRate: json.Number(ti.Rate), TaxAmount: decimal(ti.Tax, b.Currency),
			TaxableAmount: decimal(ti.Taxable, b.Currency)}
	}
	carriedFrom := make([]ref, len(b.CarriedFrom))
	for i, id := range b.CarriedFrom {
		carriedFrom[i] = ref{ID: id, Href: BillPath + "/" + id, ReferredType: "CustomerBill"}
	}
	var carriedTo *ref
	if b.CarriedTo != "" {
		carriedTo = &ref{ID: b.CarriedTo, Href: BillPath + "/" + b.CarriedTo, ReferredType: "CustomerBill"}
	}
	payments := make([]paymentRef, len(b.Allocations))
	for i, a := range b.Allocations {
		payments[i] = fromAllocation(a, b.Currency)
	}
	return billDTO{
		PaidAmount: decimal(b.Paid, b.Currency), Payment: payments,
		ID: b.ID, Href: BillPath + "/" + b.ID, BillDate: b.BillDate.Format(time.RFC3339),
		PaymentDueDate: p.DueDate(b.BillDate).Format(time.RFC3339),
		LastUpdate:     b.BillDate.Format(time.RFC3339), Category: "normal", State: b.State,
		BillingPeriod:              period{StartDateTime: b.PeriodStart.Format(time.RFC3339), EndDateTime: b.PeriodEnd.Format(time.RFC3339)},
		AmountDue:                  decimal(b.AmountDue(), b.Currency),
		RemainingAmount:            decimal(b.AmountDue(), b.Currency),
		PaidAtCheckoutAmount:       decimal(b.Prepaid, b.Currency),
		CarriedCreditAmount:        decimal(b.CarriedCredit, b.Currency),
		CreditBalance:              decimal(b.CreditBalance(), b.Currency),
		CarriedFrom:                carriedFrom,
		CarriedTo:                  carriedTo,
		Collection:                 fromCollection(b.Collection, b.Currency),
		Dunning:                    fromDunning(b.Dunning),
		TaxExcludedAmount:          decimal(b.Net, b.Currency),
		TaxIncludedAmount:          decimal(b.Gross, b.Currency),
		TaxItem:                    taxItems,
		BillingAccount:             ref{ID: b.BillingAccountID, ReferredType: "BillingAccount"},
		AppliedCustomerBillingRate: lines,
		AtType:                     "CustomerBill",
	}
}

func fromRun(accountID string, r domain.BillRunResult, p domain.DunningPolicy) billRunDTO {
	bills := make([]billDTO, len(r.Bills))
	for i, b := range r.Bills {
		bills[i] = fromBill(b, p)
	}
	held := make([]heldDTO, len(r.Held))
	for i, h := range r.Held {
		held[i] = heldDTO{ID: h.ChargeID, Reason: h.Reason}
	}
	written := make([]writeOffDTO, len(r.WrittenOff))
	for i, w := range r.WrittenOff {
		written[i] = writeOffDTO{
			Bill: ref{ID: w.BillID, ReferredType: "CustomerBill"}, Payment: ref{ID: w.PaymentID, ReferredType: "Payment"},
			OrderID: w.OrderID, Amount: decimal(w.Amount, w.Currency),
		}
	}
	return billRunDTO{
		BillingAccount: ref{ID: accountID, ReferredType: "BillingAccount"}, Period: r.Period, State: r.State,
		CustomerBill: bills, HeldCharge: held, WrittenOff: written, AtType: "BillRun",
	}
}

// creditNoteDTO is a credit note (not part of TMF678, which has none): the credit of the unused
// days of the period a customer started when the product ended part-way through it. Its amounts are
// the credited amounts, positive; the bill line that applies it is negative.
type creditNoteDTO struct {
	ID                string           `json:"id"`
	Href              string           `json:"href"`
	IssueDate         string           `json:"issueDate"`
	State             string           `json:"state"`
	Description       string           `json:"description"`
	BillingAccount    ref              `json:"billingAccount"`
	OriginalCharge    ref              `json:"originalCharge"`
	OriginalBill      *ref             `json:"originalBill,omitempty"`
	AppliedBill       *ref             `json:"appliedBill,omitempty"`
	CreditedPeriod    period           `json:"creditedPeriod"`
	ProRata           proRata          `json:"proRata"`
	TaxExcludedAmount money            `json:"taxExcludedAmount"`
	TaxIncludedAmount money            `json:"taxIncludedAmount"`
	AppliedTax        []lineTax        `json:"appliedTax"`
	Characteristic    []characteristic `json:"characteristic"`
	AtType            string           `json:"@type"`
}

// proRata shows how the credit was worked out: whole UTC days, the day of the termination used.
type proRata struct {
	DaysInPeriod int    `json:"daysInPeriod"`
	UnusedDays   int    `json:"unusedDays"`
	TerminatedAt string `json:"terminatedAt"`
	// ChargeTaxIncludedAmount is the gross of the credited charge.
	ChargeTaxIncludedAmount money `json:"chargeTaxIncludedAmount"`
}

func fromCreditNote(c domain.CreditNote) creditNoteDTO {
	d := creditNoteDTO{
		ID: c.ID, Href: CreditNotePath + "/" + c.ID, IssueDate: c.IssuedAt.Format(time.RFC3339), State: c.State, Description: c.Description,
		BillingAccount: ref{ID: c.BillingAccountID, ReferredType: "BillingAccount"},
		OriginalCharge: ref{ID: c.ChargeID, ReferredType: "AppliedCustomerBillingRate"},
		CreditedPeriod: period{StartDateTime: c.PeriodStart.Format(time.RFC3339), EndDateTime: c.PeriodEnd.Format(time.RFC3339)},
		ProRata: proRata{
			DaysInPeriod: c.DaysInPeriod, UnusedDays: c.UnusedDays, TerminatedAt: c.TerminatedAt.Format(time.RFC3339),
			ChargeTaxIncludedAmount: decimal(c.ChargeGross, c.Currency),
		},
		TaxExcludedAmount: decimal(c.Net, c.Currency), TaxIncludedAmount: decimal(c.Gross, c.Currency),
		AppliedTax: []lineTax{{TaxRate: json.Number(c.TaxRate), TaxAmount: decimal(c.Tax, c.Currency)}},
		Characteristic: []characteristic{
			{Name: "orderId", Value: c.OrderID}, {Name: "itemId", Value: c.ItemID}, {Name: "offeringId", Value: c.OfferingID},
			{Name: "terminationOrderId", Value: c.TerminationOrderID},
		},
		AtType: "CreditNote",
	}
	if c.OriginalBillID != "" {
		d.OriginalBill = &ref{ID: c.OriginalBillID, Href: BillPath + "/" + c.OriginalBillID, ReferredType: "CustomerBill"}
	}
	if c.AppliedBillID != "" {
		d.AppliedBill = &ref{ID: c.AppliedBillID, Href: BillPath + "/" + c.AppliedBillID, ReferredType: "CustomerBill"}
	}
	return d
}

// allocationDTO is the answer of a payment allocation: the later payments it allocated to their
// bills, and the ones it could not (the payment names a bill that is not the account's, or does not
// exist, or has another currency).
type allocationDTO struct {
	BillingAccount ref              `json:"billingAccount"`
	Allocated      []allocatedDTO   `json:"allocated"`
	Skipped        []skippedPayment `json:"skipped"`
	Reversed       []reversedDTO    `json:"reversed"`
	AtType         string           `json:"@type"`
}

type allocatedDTO struct {
	Payment ref   `json:"payment"`
	Bill    ref   `json:"bill"`
	Amount  money `json:"amount"`
}

// reversedDTO is a payment Account Payment voided or refunded after it was allocated: its
// allocation was taken off the bill that held it again. Status is the payment's status.
type reversedDTO struct {
	Payment ref    `json:"payment"`
	Bill    ref    `json:"bill"`
	Amount  money  `json:"amount"`
	Status  string `json:"status"`
}

type skippedPayment struct {
	PaymentID string `json:"paymentId"`
	Reason    string `json:"reason"`
}

func fromAllocationResult(accountID string, r domain.AllocationResult) allocationDTO {
	allocated := make([]allocatedDTO, len(r.Allocated))
	for i, a := range r.Allocated {
		allocated[i] = allocatedDTO{
			Payment: ref{ID: a.PaymentID, Href: PaymentPath + "/" + a.PaymentID, ReferredType: "Payment"},
			Bill:    ref{ID: a.BillID, Href: BillPath + "/" + a.BillID, ReferredType: "CustomerBill"},
			Amount:  decimal(a.Amount, a.Currency),
		}
	}
	skipped := make([]skippedPayment, len(r.Skipped))
	for i, s := range r.Skipped {
		skipped[i] = skippedPayment{PaymentID: s.PaymentID, Reason: s.Reason}
	}
	reversed := make([]reversedDTO, len(r.Reversed))
	for i, a := range r.Reversed {
		reversed[i] = reversedDTO{
			Payment: ref{ID: a.PaymentID, Href: PaymentPath + "/" + a.PaymentID, ReferredType: "Payment"},
			Bill:    ref{ID: a.BillID, Href: BillPath + "/" + a.BillID, ReferredType: "CustomerBill"},
			Amount:  decimal(a.Amount, a.Currency), Status: a.ReversedStatus,
		}
	}
	return allocationDTO{
		BillingAccount: ref{ID: accountID, ReferredType: "BillingAccount"}, Allocated: allocated, Skipped: skipped, Reversed: reversed, AtType: "PaymentAllocation",
	}
}
