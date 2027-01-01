package publisher

import (
	"context"
	"fmt"
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// Routing keys of the dunning events, on ex.domain.billing beside evt.bill.issued
// (docs/interfaces/billing-invoicing.json). No queue is bound to them yet: the consumers (the
// reminder notification, the service suspension) are follow-up tasks, and an event nobody is bound
// to is dropped by the broker, which is harmless because the record of what happened is the
// bill_dunning row and the bill's API.
const (
	EvtBillOverdue             = "evt.bill.overdue"
	EvtBillReminder            = "evt.bill.reminder"
	EvtBillSuspensionRequested = "evt.bill.suspension.requested"
	EvtBillOverdueResolved     = "evt.bill.overdue.resolved"
)

var dunningKeys = map[string]string{
	domain.DunningEventOverdue:    EvtBillOverdue,
	domain.DunningEventReminder:   EvtBillReminder,
	domain.DunningEventSuspension: EvtBillSuspensionRequested,
	domain.DunningEventResolved:   EvtBillOverdueResolved,
}

// dunningPayload is the body of the four dunning events. Amounts are decimal strings with two
// fraction digits; the customer is the opaque id, with no name, address or contact.
type dunningPayload struct {
	BillID           string `json:"billId"`
	BillingAccountID string `json:"billingAccountId"`
	CustomerID       string `json:"customerId"`
	Currency         string `json:"currency"`
	AmountDue        string `json:"amountDue"`
	OverdueAt        string `json:"overdueAt"`
	DaysOverdue      int    `json:"daysOverdue"`
	// ReminderNumber is set on evt.bill.reminder only (1 is the first).
	ReminderNumber int `json:"reminderNumber,omitempty"`
	// SuspensionRequested and RemainingOverdueBills are set on evt.bill.overdue.resolved only.
	SuspensionRequested   *bool  `json:"suspensionRequested,omitempty"`
	RemainingOverdueBills *int   `json:"remainingOverdueBills,omitempty"`
	OccurredAt            string `json:"occurredAt"`
}

func toDunningPayload(e domain.DunningEvent) dunningPayload {
	p := dunningPayload{
		BillID: e.BillID, BillingAccountID: e.BillingAccountID, CustomerID: e.BillingAccountID, Currency: e.Currency,
		AmountDue: domain.FormatMinor(e.AmountDue), OverdueAt: e.OverdueAt.UTC().Format(time.RFC3339), DaysOverdue: e.DaysOverdue,
		OccurredAt: e.OccurredAt.UTC().Format(time.RFC3339),
	}
	if e.Kind == domain.DunningEventReminder {
		p.ReminderNumber = e.ReminderNumber
	}
	if e.Kind == domain.DunningEventResolved {
		p.SuspensionRequested, p.RemainingOverdueBills = &e.SuspensionRequested, &e.RemainingOverdueBills
	}
	return p
}

var _ ports.DunningPublisher = (*OutboxPublisher)(nil)

// PublishDunning records the dunning event of a kind in the outbox.
func (p *OutboxPublisher) PublishDunning(ctx context.Context, e domain.DunningEvent) error {
	key, ok := dunningKeys[e.Kind]
	if !ok {
		return fmt.Errorf("unknown dunning event kind %q", e.Kind)
	}
	return p.save(ctx, key, toDunningPayload(e))
}
