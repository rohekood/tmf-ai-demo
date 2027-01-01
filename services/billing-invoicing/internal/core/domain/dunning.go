package domain

import (
	"errors"
	"fmt"
	"time"
)

// Dunning is what Billing does about a bill the customer has not paid by its due date: it notices
// the bill is overdue, says so (reminder events) and, later, asks for the customer's service to be
// suspended (a suspension-request event). It never charges anything: collection (collection.go) is
// the only thing that moves money, and only under the customer's consent; a customer who paid
// late is not refunded anything (refunds happen only on request).
//
// TMF678 CustomerBill has no overdue state: its state values describe what was paid (new,
// partiallyPaid, settled, ...), and lateness is left to paymentDueDate against remainingAmount. So
// CustomerBill.state is left alone (BillState) and the overdue fact is its own record, the bill's
// Dunning, an addition to the TMF678 bill in the API.

// Dunning record states.
const (
	// DunningOverdue: the bill is past its due date plus grace and still owes money.
	DunningOverdue = "overdue"
	// DunningResolved: the bill owes nothing any more (paid, credited or reversed to zero).
	DunningResolved = "resolved"
)

// Dunning event kinds, the events Billing publishes about an overdue bill.
const (
	// DunningEventOverdue: the bill became overdue (or became due again after it was resolved).
	DunningEventOverdue = "overdue"
	// DunningEventReminder: another payment reminder is due (ReminderNumber says which).
	DunningEventReminder = "reminder"
	// DunningEventSuspension: Billing asks for the customer's service to be suspended.
	DunningEventSuspension = "suspensionRequested"
	// DunningEventResolved: the overdue bill owes nothing any more; SuspensionRequested says whether
	// a suspension was asked for it, so the consumer can lift it when RemainingOverdueBills is 0.
	DunningEventResolved = "resolved"
)

// Steps of a dunning plan.
const (
	StepResolve = "resolve"
	StepReopen  = "reopen"
	StepRemind  = "remind"
	StepSuspend = "suspend"
)

const (
	hoursPerDay  = 24
	maxPolicyDay = 3650
)

// DunningRecord is the bills' dunning row: one per bill that became overdue.
type DunningRecord struct {
	BillID           string
	BillingAccountID string
	State            string
	// OverdueAt is when the bill became overdue: its bill date plus the payment terms and the grace.
	OverdueAt     time.Time
	RemindersSent int
	// LastReminderAt is zero until the first reminder.
	LastReminderAt time.Time
	// SuspensionRequestedAt is zero until a suspension was asked for.
	SuspensionRequestedAt time.Time
	// ResolvedAt is zero while the bill is overdue.
	ResolvedAt time.Time
	UpdatedAt  time.Time
}

// DunningCase is a bill with what the plan needs to know: the bill's facts and its dunning record
// (State is empty when the bill has none yet).
type DunningCase struct {
	DunningRecord
	Currency string
	BillDate time.Time
	// AmountDue is what the bill owes now, in cents (Bill.AmountDue).
	AmountDue int64
}

// DunningStep is one thing to do for a case.
type DunningStep struct {
	Kind string
	// Reminder is the number of the reminder (StepRemind): 1 is the first.
	Reminder int
}

// DunningEvent is what is published about a case.
type DunningEvent struct {
	Kind             string
	BillID           string
	BillingAccountID string
	Currency         string
	// AmountDue is in cents.
	AmountDue   int64
	OverdueAt   time.Time
	DaysOverdue int
	// ReminderNumber is set on a reminder.
	ReminderNumber int
	// SuspensionRequested and RemainingOverdueBills are set on a resolution.
	SuspensionRequested   bool
	RemainingOverdueBills int
	OccurredAt            time.Time
}

// DunningPolicy is the schedule of the dunning. Every number is a business value the owner has not
// decided yet: DefaultDunningPolicy is a placeholder, and the deployment sets its own through the
// DUNNING_* settings.
type DunningPolicy struct {
	// PaymentTermsDays: the bill's due date is its bill date plus this many days (TMF678
	// paymentDueDate).
	PaymentTermsDays int
	// GraceDays: the bill is overdue GraceDays after its due date, which also outlasts the
	// collection worker's retries, so a bill being charged is not chased.
	GraceDays int
	// ReminderDays: a reminder is due this many days after the bill became overdue, ascending.
	ReminderDays []int
	// SuspendAfterDays asks for a suspension this many days after the bill became overdue; 0 never.
	SuspendAfterDays int
	// SuspendMinAmount is the least amount due (in cents) that is suspended for; 0 is any amount.
	SuspendMinAmount int64
}

// DefaultDunningPolicy returns the placeholder schedule (not an owner decision): 14 days' terms, 3
// days' grace, reminders 3 and 10 days after the bill is overdue, a suspension request after 30 days
// for any amount.
func DefaultDunningPolicy() DunningPolicy {
	return DunningPolicy{PaymentTermsDays: 14, GraceDays: 3, ReminderDays: []int{3, 10}, SuspendAfterDays: 30}
}

// Validate refuses a schedule that cannot work: a negative or absurd number, reminders that are
// not positive and strictly ascending.
func (p DunningPolicy) Validate() error {
	for name, v := range map[string]int{"payment terms days": p.PaymentTermsDays, "grace days": p.GraceDays, "suspend after days": p.SuspendAfterDays} {
		if v < 0 || v > maxPolicyDay {
			return fmt.Errorf("dunning %s must be between 0 and %d, got %d", name, maxPolicyDay, v)
		}
	}
	if p.SuspendMinAmount < 0 {
		return errors.New("dunning suspension minimum amount must not be negative")
	}
	prev := 0
	for _, d := range p.ReminderDays {
		if d <= prev || d > maxPolicyDay {
			return fmt.Errorf("dunning reminder days must be positive, ascending and at most %d, got %v", maxPolicyDay, p.ReminderDays)
		}
		prev = d
	}
	return nil
}

func addDays(t time.Time, days int) time.Time {
	return t.UTC().Add(time.Duration(days) * hoursPerDay * time.Hour)
}

// DueDate is the date a bill issued at billDate has to be paid by: the bill date plus the payment
// terms (TMF678 CustomerBill.paymentDueDate).
func (p DunningPolicy) DueDate(billDate time.Time) time.Time {
	return addDays(billDate, p.PaymentTermsDays)
}

// OverdueAt is when a bill issued at billDate becomes overdue: its due date plus the grace.
func (p DunningPolicy) OverdueAt(billDate time.Time) time.Time {
	return addDays(p.DueDate(billDate), p.GraceDays)
}

// BilledBefore is the latest bill date of a bill that is overdue at now.
func (p DunningPolicy) BilledBefore(now time.Time) time.Time {
	return addDays(now, -(p.PaymentTermsDays + p.GraceDays))
}

// Plan says what to do for an open case at now: nothing, or in order the steps that follow from the
// schedule. A resolved record whose bill owes money again is reopened (a reversed payment); an
// overdue one whose bill owes nothing is resolved. Reminders that a long pause left due are not all
// sent: only the latest is (its number says how many were due), so a customer is never sent three
// reminders at once.
func (p DunningPolicy) Plan(c DunningCase, now time.Time) []DunningStep {
	switch {
	case c.State == DunningResolved && c.AmountDue > 0:
		return []DunningStep{{Kind: StepReopen}}
	case c.State != DunningOverdue:
		return nil
	case c.AmountDue <= 0:
		return []DunningStep{{Kind: StepResolve}}
	}
	var steps []DunningStep
	due := 0
	for _, d := range p.ReminderDays {
		if !now.Before(addDays(c.OverdueAt, d)) {
			due++
		}
	}
	if due > c.RemindersSent {
		steps = append(steps, DunningStep{Kind: StepRemind, Reminder: due})
	}
	if p.SuspendAfterDays > 0 && c.SuspensionRequestedAt.IsZero() && !now.Before(addDays(c.OverdueAt, p.SuspendAfterDays)) && c.AmountDue >= p.SuspendMinAmount {
		steps = append(steps, DunningStep{Kind: StepSuspend})
	}
	return steps
}

// Event builds the event of a kind for the case at now.
func (c DunningCase) Event(kind string, now time.Time) DunningEvent {
	return DunningEvent{
		Kind: kind, BillID: c.BillID, BillingAccountID: c.BillingAccountID, Currency: c.Currency, AmountDue: max(c.AmountDue, 0),
		OverdueAt: c.OverdueAt, DaysOverdue: max(int(now.Sub(c.OverdueAt).Hours()/hoursPerDay), 0),
		SuspensionRequested: !c.SuspensionRequestedAt.IsZero(), OccurredAt: now.UTC(),
	}
}
