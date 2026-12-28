// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
)

// ChargeSource reads the charges of a billing account from Rating.
type ChargeSource interface {
	// Charges returns every charge Rating has on the billing account; it wraps
	// domain.ErrChargesUnavailable when Rating cannot be read.
	Charges(ctx context.Context, billingAccountID string) ([]domain.RatedCharge, error)
}

// Repository stores the bills. Every write takes the context's transaction
// (TransactionManager.Run), so the audit trigger records who changed what.
type Repository interface {
	// LockAccount serialises bill runs of one billing account until the transaction ends.
	LockAccount(ctx context.Context, billingAccountID string) error
	// BillsOfPeriod returns the bills of the billing account for the period (one per currency).
	BillsOfPeriod(ctx context.Context, billingAccountID, period string) ([]domain.Bill, error)
	// BilledCharges returns which of the charge ids are on a bill.
	BilledCharges(ctx context.Context, chargeIDs []string) (map[string]bool, error)
	// RecordTerminations stores that the products of the billing account ended (idempotent per
	// order item: the first end date stands).
	RecordTerminations(ctx context.Context, billingAccountID string, ended []domain.Termination, terminationOrderID string) error
	// Terminations returns the ended products of the billing account, with whether their credit
	// is settled.
	Terminations(ctx context.Context, billingAccountID string) ([]domain.Termination, error)
	// SaveCredits stores the credit notes (one per credited charge: a charge that has one is not
	// credited again) and marks the terminations as settled, in the transaction of the context.
	SaveCredits(ctx context.Context, billingAccountID string, notes []domain.CreditNote, settled []domain.Termination, now time.Time) error
	// UnappliedCredits returns the issued credit notes of the billing account made before
	// the instant, oldest first.
	UnappliedCredits(ctx context.Context, billingAccountID string, before time.Time) ([]domain.CreditNote, error)
	// OpenCreditBalances returns the bills of the billing account that ended before the instant and
	// owe the customer money (a negative amount due) that no later bill has taken over, oldest
	// first, with what each owes.
	OpenCreditBalances(ctx context.Context, billingAccountID string, before time.Time) ([]domain.CreditBalance, error)
	GetCreditNote(ctx context.Context, id string) (domain.CreditNote, error)
	// ListCreditNotes returns the billing account's credit notes, newest first, and their total.
	ListCreditNotes(ctx context.Context, billingAccountID string, offset, limit int) ([]domain.CreditNote, int64, error)
	// CreateBills stores the bills and their lines and marks the credit notes their credit lines
	// apply as applied; a credit note that is not issued any more is an error (the run rolls back).
	// It also marks the bills whose credit balance a new bill takes over (CarriedFrom) as carried
	// to it; a balance that is already carried is an error too.
	CreateBills(ctx context.Context, bills []domain.Bill) error
	GetBill(ctx context.Context, id string) (domain.Bill, error)
	// ListBills returns the billing account's bills, newest first, and their total.
	ListBills(ctx context.Context, billingAccountID string, offset, limit int) ([]domain.Bill, int64, error)
}

// EventPublisher records the events of the service. It does not publish: the adapter writes the
// event to the transactional outbox on the transaction of the state change (the context's, so it
// must be called inside TransactionManager.Run), and a relay publishes it to the broker.
type EventPublisher interface {
	// PublishBillIssued records evt.bill.issued for a bill the run just made. The customer is
	// told once per bill id: delivery is at-least-once, the consumer de-duplicates on the bill.
	PublishBillIssued(ctx context.Context, bill domain.Bill) error
}

// TransactionManager runs fn in one database transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// Invoicing is what the REST handlers call.
type Invoicing interface {
	// RunBill bills the unbilled charges of the billing account rated before the end of the period
	// ("YYYY-MM", empty for the current month).
	RunBill(ctx context.Context, billingAccountID, period string) (domain.BillRunResult, error)
	GetBill(ctx context.Context, id string) (domain.Bill, error)
	ListBills(ctx context.Context, billingAccountID string, offset, limit int) ([]domain.Bill, int64, error)
	// ProductsTerminated handles evt.order.management.termination.requested: it records that the
	// products ended, so no charge rated from their end on is billed, and credits the unused days of
	// the period each started (a credit note per ended item, applied on the next bill). Idempotent;
	// domain.ErrInvalidEvent marks an event that can never succeed. When Rating cannot be read the
	// termination is still recorded and the credit is settled by the next bill run.
	ProductsTerminated(ctx context.Context, evt domain.TerminationEvent) error
	GetCreditNote(ctx context.Context, id string) (domain.CreditNote, error)
	ListCreditNotes(ctx context.Context, billingAccountID string, offset, limit int) ([]domain.CreditNote, int64, error)
}
