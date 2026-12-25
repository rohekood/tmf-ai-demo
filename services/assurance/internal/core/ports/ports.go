// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"time"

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
