// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"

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
