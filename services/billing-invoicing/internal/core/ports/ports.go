// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"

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
	// Terminations returns the ended products of the billing account.
	Terminations(ctx context.Context, billingAccountID string) ([]domain.Termination, error)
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
	// products ended, so no charge rated from their end on is billed. Idempotent;
	// domain.ErrInvalidEvent marks an event that can never succeed.
	ProductsTerminated(ctx context.Context, evt domain.TerminationEvent) error
}
