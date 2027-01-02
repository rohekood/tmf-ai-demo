// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/assurance/internal/core/domain"
)

// Repository stores the tickets. Every write takes the context's transaction
// (TransactionManager.Run), so the audit trigger records who changed what.
type Repository interface {
	// CreateTicket stores the ticket unless its source key already has one, and returns the stored
	// ticket (the existing one when it was not inserted) with whether it was inserted.
	CreateTicket(ctx context.Context, t domain.Ticket) (stored domain.Ticket, inserted bool, err error)
	// FindTicket returns the ticket by id; forUpdate locks its row until the transaction ends, so
	// concurrent status changes of it take turns.
	FindTicket(ctx context.Context, id string, forUpdate bool) (domain.Ticket, error)
	// SaveTransition stores the status, reason, resolution and dates of t.
	SaveTransition(ctx context.Context, t domain.Ticket) error
	ListTickets(ctx context.Context, f domain.TicketFilter) ([]domain.Ticket, int64, error)
	// ListOverdue returns the ids of the open tickets (acknowledged or inProgress) whose due date
	// is before now and that were not marked breached, oldest due date first, without locking them.
	ListOverdue(ctx context.Context, now time.Time, limit int) ([]string, error)
	// LockOverdue locks the ticket's row if it is still overdue by the ListOverdue criteria. SKIP
	// LOCKED makes a row somebody else holds (a status change, another replica) count as
	// domain.ErrNotFound instead of waiting for it.
	LockOverdue(ctx context.Context, id string, now time.Time) (domain.Ticket, error)
	// SaveBreach stores the breach date of t.
	SaveBreach(ctx context.Context, t domain.Ticket) error
}

// TransactionManager runs fn in one database transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// EventPublisher records the ticket events. It must be called inside TransactionManager.Run: the
// event commits or rolls back with the change.
type EventPublisher interface {
	// PublishCreated records evt.troubleticket.created.
	PublishCreated(ctx context.Context, t domain.Ticket) error
	// PublishResolved records evt.troubleticket.resolved: the signal to resume the process.
	PublishResolved(ctx context.Context, t domain.Ticket) error
	// PublishSLABreached records evt.troubleticket.sla.breached.
	PublishSLABreached(ctx context.Context, t domain.Ticket) error
}

// SLAMonitor is what the monitor loop calls.
type SLAMonitor interface {
	// BreachOverdue marks every open ticket whose due date passed as breached, once, and records
	// evt.troubleticket.sla.breached with it. It returns how many it marked; a ticket that fails
	// is logged and skipped and the first error returned after the rest were tried.
	BreachOverdue(ctx context.Context) (int, error)
}

// Assurance is what the event handlers and the REST handlers call.
type Assurance interface {
	// OpenTicket opens the ticket, once per source key: it reports whether the ticket is new
	// (false: the stored ticket of that key is returned unchanged and nothing is announced).
	OpenTicket(ctx context.Context, r domain.TicketRequest) (ticket domain.Ticket, created bool, err error)
	// Transition moves the ticket to the requested status; a request for the status it is in is
	// answered with the ticket unchanged and announces nothing.
	Transition(ctx context.Context, r domain.TransitionRequest) (domain.Ticket, error)
	GetTicket(ctx context.Context, id string) (domain.Ticket, error)
	ListTickets(ctx context.Context, f domain.TicketFilter) ([]domain.Ticket, int64, error)
}

// OrderSLARepository stores the order level SLA clocks. Every write takes the context's
// transaction (TransactionManager.Run).
type OrderSLARepository interface {
	// CreateOrderSLA stores the clock unless the order has one already (unique order id) and
	// reports whether it was inserted.
	CreateOrderSLA(ctx context.Context, s domain.OrderSLA) (inserted bool, err error)
	// FindOrderSLA returns the order's clock (or tombstone, or pending row) without locking it,
	// domain.ErrNotFound when the order has none.
	FindOrderSLA(ctx context.Context, orderID string) (domain.OrderSLA, error)
	// LockOrderSLA returns the order's clock with its row locked until the transaction ends (it
	// waits for a holder), domain.ErrNotFound when the order has none.
	LockOrderSLA(ctx context.Context, orderID string) (domain.OrderSLA, error)
	// SaveOrderSLAClose stores the status and close date of s.
	SaveOrderSLAClose(ctx context.Context, s domain.OrderSLA) error
	// ListPendingOrders returns the pending orders whose next lookup is due at now, oldest first.
	ListPendingOrders(ctx context.Context, now time.Time, limit int) ([]domain.OrderSLA, error)
	// ClaimPendingOrder takes a pending order for a lookup: if it is still pending and due at now
	// it moves the next attempt to until (the lease) and returns the row (SKIP LOCKED: a row
	// another replica or a fulfilment holds, one that is no longer due or no longer pending, is
	// domain.ErrNotFound). Run it in its own short transaction, before the RPC, so only the
	// replica that claimed the row asks Customer Management.
	ClaimPendingOrder(ctx context.Context, id string, now, until time.Time) (domain.OrderSLA, error)
	// LockPendingOrder locks the order if it is still pending and still claimed by the caller, i.e.
	// its next attempt is the until the claim set (SKIP LOCKED: a row a fulfilment holds, one that
	// was closed meanwhile, or one another replica claimed after the lease ended is
	// domain.ErrNotFound).
	LockPendingOrder(ctx context.Context, id string, claimedUntil time.Time) (domain.OrderSLA, error)
	// SaveOrderSLAClassification stores what a lookup of a pending order decided: status, due
	// date, close date and the retry state.
	SaveOrderSLAClassification(ctx context.Context, s domain.OrderSLA) error
	// ListOverdueOrders returns the ids of the open, unmarked clocks whose due date is before now,
	// longest overdue first, without locking them.
	ListOverdueOrders(ctx context.Context, now time.Time, limit int) ([]string, error)
	// LockOverdueOrder locks the clock if it is still overdue by the ListOverdueOrders criteria.
	// SKIP LOCKED makes a row somebody else holds (a fulfilment, another replica) count as
	// domain.ErrNotFound instead of waiting for it.
	LockOverdueOrder(ctx context.Context, id string, now time.Time) (domain.OrderSLA, error)
	// SaveOrderSLABreach stores the breach date of s.
	SaveOrderSLABreach(ctx context.Context, s domain.OrderSLA) error
}

// OrderSLAStats reads the gauges of the pending order starts.
type OrderSLAStats interface {
	// PendingOrderStats counts the pending orders (due or not) and returns the placement time of
	// the oldest one (nil when there is none).
	PendingOrderStats(ctx context.Context) (count int64, oldestPlacedAt *time.Time, err error)
}

// OrderSLAPublisher records the order clock events. It must be called inside
// TransactionManager.Run: the event commits or rolls back with the change.
type OrderSLAPublisher interface {
	// PublishOrderSLABreached records evt.order.sla.breached.
	PublishOrderSLABreached(ctx context.Context, s domain.OrderSLA) error
}

// Customers answers what Assurance needs to know of a customer: its party type, from Customer
// Management (query.customer.get).
type Customers interface {
	// PartyType returns the customer's party type (empty when Customer Management records none);
	// an unknown customer is domain.ErrNotFound, any other failure is retried later.
	PartyType(ctx context.Context, customerID string) (string, error)
}

// OrderSLA is what the order event handlers call.
type OrderSLA interface {
	// StartOrderClock starts the clock of a placed order when its customer is B2B, once per order;
	// it reports whether a clock was started. A customer that cannot be classified is
	// domain.ErrUnclassifiedCustomer. A failed lookup (Customer Management down) is not an error:
	// the order is kept pending and the monitor asks again. An order that already has a row (a
	// redelivery, or one that ended before this event) starts nothing.
	StartOrderClock(ctx context.Context, o domain.PlacedOrder) (started bool, err error)
	// EndOrderClock ends the order's open clock as fulfilled or cancelled; an order without a clock
	// (not B2B) or with an ended one changes nothing. It reports whether a clock ended.
	EndOrderClock(ctx context.Context, orderID, status string) (ended bool, err error)
}

// ErasureGuard answers whether a customer was erased (docs/architecture/PERSONAL_DATA.md 4.5), for
// the writes that could recreate what the erase removed.
type ErasureGuard interface {
	// IsErased reports whether the tombstone ledger holds the customer. It takes the customer's lock
	// until the end of the transaction, so a ticket that read "not erased" cannot commit after an
	// erase that already looked for the customer's tickets. It needs a transaction.
	IsErased(ctx context.Context, customerID string) (bool, error)
}

// ErasureStore holds the data operations of the erase of a customer. Every method needs a
// transaction (TransactionManager.Run): the erase is one local transaction (4.3).
type ErasureStore interface {
	ErasureGuard
	// LockCustomer takes the customer's lock until the end of the transaction, before anything is
	// read or written for the erase.
	LockCustomer(ctx context.Context, customerID string) error
	// Anonymise scrubs the outbox rows naming the customer, removes the free text and the customer
	// link of the customer's tickets and redacts the audit rows (4.6, 4.8, 4.9), in that order.
	// tombstone is the erased-<uuid> id of this run. It is idempotent.
	Anonymise(ctx context.Context, customerID, tombstone string) (domain.ErasureResult, error)
	// RecordErased writes the customer to the tombstone ledger (4.5).
	RecordErased(ctx context.Context, customerID string) error
	// QueueConfirmation stores evt.privacy.customer.erased in the outbox (4.10), without a user.
	QueueConfirmation(ctx context.Context, c erasure.Confirmation) error
}

// ErasureUseCase is what the evt.customer.deleted consumer needs.
type ErasureUseCase interface {
	// EraseCustomer erases the customer and queues the confirmation, in one transaction. It is
	// idempotent: a second call changes nothing and confirms again.
	EraseCustomer(ctx context.Context, customerID string) error
}
