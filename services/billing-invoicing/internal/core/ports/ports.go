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

// PaymentSource reads the payments of a billing account from Account Payment.
type PaymentSource interface {
	// Payments returns every payment of the customer's billing account (the id of the bill's
	// billing account is the customer id; the source finds the account's own id through the
	// customer). A customer without an account has no payments: an empty list, not an error. It wraps
	// domain.ErrPaymentsUnavailable when Account Payment cannot be read.
	Payments(ctx context.Context, billingAccountID string) ([]domain.Payment, error)
}

// OrderSource reads an order from Order Management: where Billing finds the checkout saga of an
// order completed before it recorded the link from evt.order.management.completed.
type OrderSource interface {
	// CompletedOrder returns the saga and customer of the order, as the completed event would have
	// carried them. It answers false, with no error, for an order that is unknown or not completed
	// (it has no link to record); any other failure is an error.
	CompletedOrder(ctx context.Context, orderID string) (domain.OrderCompletedEvent, bool, error)
}

// PaymentCollector charges an issued bill through Account Payment, to the payment method the
// customer has on file there. Billing never sees the method.
type PaymentCollector interface {
	// Collect asks Account Payment to charge the bill. Account Payment charges once per bill (the
	// bill id is the idempotency key it derives), so asking again, after a failure or a restart in
	// the middle, never charges twice and answers the first result. A definite answer, a captured
	// payment or a refusal with its reason, is returned; anything that may pass (Account Payment or
	// the gateway unreachable, a token that could not be had) wraps domain.ErrCollectionUnavailable.
	Collect(ctx context.Context, charge domain.CollectionCharge) (domain.CollectionResult, error)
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
	// CreateBills stores the bills and their lines and the checkout payments allocated to them
	// (Bill.Allocations), and marks the credit notes their credit lines
	// apply as applied; a credit note that is not issued any more is an error (the run rolls back).
	// It also marks the bills whose credit balance a new bill takes over (CarriedFrom) as carried
	// to it; a balance that is already carried is an error too.
	CreateBills(ctx context.Context, bills []domain.Bill) error
	GetBill(ctx context.Context, id string) (domain.Bill, error)
	// RecordOrder stores which checkout saga paid for the order of the billing account (idempotent
	// per order: the first stands).
	RecordOrder(ctx context.Context, billingAccountID, orderID, sagaID string) error
	// OrderSagas returns the checkout saga of each of the orders that are recorded.
	OrderSagas(ctx context.Context, orderIDs []string) (map[string]string, error)
	// AllocatedPayments returns the allocations of the payments: what bills took of them.
	AllocatedPayments(ctx context.Context, paymentIDs []string) ([]domain.Allocation, error)
	// AllocateToBill stores a later payment's allocation (the allocation's Kind is AllocBill) and
	// adds its amount to the bill's paid amount and moves the bill's state, in the transaction of
	// the context. When the named bill's credit balance was already carried to a later bill, the
	// payment goes to the bill that holds that credit now (the end of the carry chain), so the
	// money is never stranded on a bill nothing reads any more; it returns the allocation as stored
	// (its BillID is that bill). It is idempotent per payment: it returns false, changing nothing,
	// when the payment is already allocated.
	AllocateToBill(ctx context.Context, a domain.Allocation) (domain.Allocation, bool, error)
	// ReverseAllocation takes the allocation of a later payment of the billing account off the bill that holds it, because
	// Account Payment voided or refunded the payment (status is that status): the bill's paid amount
	// falls by it and its state follows, and when the bill's credit balance was carried on, the
	// credit it lost is taken off the bills that carried it, down the carry chain, so the books
	// stay what the allocations say. The allocation row stays, marked reversed. It is idempotent
	// per payment: it returns false, changing nothing, when the payment has no allocation (of that
	// account: another account's payment id is never touched) or its
	// allocation is reversed already; otherwise the allocation as reversed.
	ReverseAllocation(ctx context.Context, billingAccountID, paymentID, status string, now time.Time) (domain.Allocation, bool, error)
	// ClaimCollections moves up to limit collections that are due (pending with their attempt time
	// reached, or collecting or charged with their lease run out: a worker died) to collecting (a
	// charged one stays charged), counts the attempt and leases them until now+lease, and returns
	// them. Rows are taken FOR UPDATE SKIP LOCKED, so two replicas never claim the same row. Call it
	// in a transaction of its own that commits at once.
	ClaimCollections(ctx context.Context, now time.Time, lease time.Duration, limit int) ([]domain.Collection, error)
	// UpdateCollection applies the update to the bill's collection if it is in one of the states
	// in from, and reports whether it did: a collection that moved on (another worker finished it
	// after this one's lease ran out) is left alone, so a terminal state is never overwritten.
	UpdateCollection(ctx context.Context, billID string, from []string, u domain.CollectionUpdate, now time.Time) (bool, error)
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
	// OrderCompleted handles evt.order.management.completed: it records which checkout saga paid for
	// the order, so the bill can link the recurring charges of the order to that payment. Idempotent;
	// domain.ErrInvalidEvent marks an event that can never succeed.
	OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error
	// AllocatePayments reads the payments of the billing account from Account Payment and allocates
	// the later ones (captured, naming a bill of the account) to their bills: each reduces the bill's
	// amount due and moves its state, once per payment. A bill run does the same first, so a periodic
	// run keeps the bills current. It wraps domain.ErrPaymentsUnavailable when Account Payment cannot
	// be read.
	AllocatePayments(ctx context.Context, billingAccountID string) (domain.AllocationResult, error)
}
