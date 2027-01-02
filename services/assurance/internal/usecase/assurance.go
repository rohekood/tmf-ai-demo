// Package usecase implements the Assurance use cases.
package usecase

import (
	"context"
	"log/slog"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
)

// Service implements ports.Assurance.
type Service struct {
	repo ports.Repository
	tm   ports.TransactionManager
	pub  ports.EventPublisher
	now  func() time.Time
	sla  domain.SLARules
	// guard answers whether a customer was erased (nil: no guard, the erasure consumer is off).
	guard ports.ErasureGuard
}

// Option configures a Service.
type Option func(*Service)

// WithClock replaces the clock, for tests.
func WithClock(now func() time.Time) Option { return func(s *Service) { s.now = now } }

// WithSLARules replaces the SLA rule table (default domain.DefaultSLARules).
func WithSLARules(r domain.SLARules) Option { return func(s *Service) { s.sla = r } }

// WithErasureGuard makes OpenTicket check the tombstone ledger for the customer of a ticket
// (docs/architecture/PERSONAL_DATA.md 4.5): a manual ticket for an erased customer is refused
// (domain.ErrCustomerErased) and the ticket of an event is stored as the erase leaves one, under a
// tombstone id with no free text.
func WithErasureGuard(g ports.ErasureGuard) Option { return func(s *Service) { s.guard = g } }

// New returns the service over its repository, transaction manager and event publisher.
func New(repo ports.Repository, tm ports.TransactionManager, pub ports.EventPublisher, opts ...Option) *Service {
	s := &Service{repo: repo, tm: tm, pub: pub, now: time.Now, sla: domain.DefaultSLARules()}
	for _, o := range opts {
		o(s)
	}
	return s
}

var _ ports.Assurance = (*Service)(nil)

// OpenTicket stores the ticket as acknowledged together with evt.troubleticket.created, in one
// transaction. A source key is unique: a repeated event returns the stored ticket, in whatever
// status it has reached by then, and records nothing. For a customer whose erase has run (the
// guard, which also takes the customer's lock so an erase racing this ticket either removes it or
// is seen) a manual ticket is refused with domain.ErrCustomerErased, and the ticket of an event
// (a failed service order, a held order: a work item of the operators, TMF621) is stored
// anonymised, as the erase leaves a ticket, so the fallout still gets worked.
func (s *Service) OpenTicket(ctx context.Context, r domain.TicketRequest) (domain.Ticket, bool, error) {
	if err := r.Validate(); err != nil {
		return domain.Ticket{}, false, err
	}
	var ticket domain.Ticket
	var created bool
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		t := domain.NewTicket(r, s.now())
		if err := s.applyErasure(ctx, r.Source, &t); err != nil {
			return err
		}
		t.StartClock(s.sla)
		ticket, created, err = s.repo.CreateTicket(ctx, t)
		if err != nil || !created {
			return err
		}
		return s.pub.PublishCreated(ctx, ticket)
	})
	if err != nil {
		return domain.Ticket{}, false, err
	}
	if created {
		slog.InfoContext(ctx, "trouble ticket opened", "ticketId", ticket.ID, "source", ticket.Source, "orderId", ticket.OrderID, "serviceOrderId", ticket.ServiceOrderID)
	} else {
		slog.InfoContext(ctx, "trouble ticket already open for the source key", "ticketId", ticket.ID, "sourceKey", ticket.SourceKey, "status", ticket.Status)
	}
	return ticket, created, nil
}

// applyErasure anonymises the ticket of an erased customer, or refuses a manual one.
func (s *Service) applyErasure(ctx context.Context, source string, t *domain.Ticket) error {
	if s.guard == nil || t.CustomerID == "" {
		return nil
	}
	erased, err := s.guard.IsErased(ctx, t.CustomerID)
	if err != nil || !erased {
		return err
	}
	if source == domain.SourceManual {
		return domain.ErrCustomerErased
	}
	t.Anonymise(erasure.NewTombstoneID())
	return nil
}

// Transition moves the ticket under its row lock, so two requests take turns, and records
// evt.troubleticket.resolved in the same transaction when it is resolved. A request for the status
// the ticket is in changes and announces nothing (idempotent), so a repeated resolution never
// announces it twice (a consumer would resume the process twice); one the machine forbids is domain.ErrInvalidTransition.
func (s *Service) Transition(ctx context.Context, r domain.TransitionRequest) (domain.Ticket, error) {
	if err := r.Validate(); err != nil {
		return domain.Ticket{}, err
	}
	var ticket domain.Ticket
	var previous string
	var changed bool
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		if ticket, err = s.repo.FindTicket(ctx, r.ID, true); err != nil {
			return err
		}
		previous = ticket.Status
		if changed, err = ticket.Transition(r.To, r, s.now()); err != nil || !changed {
			return err
		}
		if err := s.repo.SaveTransition(ctx, ticket); err != nil {
			return err
		}
		if ticket.Status != domain.StatusResolved {
			return nil
		}
		return s.pub.PublishResolved(ctx, ticket)
	})
	if err != nil {
		return domain.Ticket{}, err
	}
	if changed {
		slog.InfoContext(ctx, "trouble ticket status changed", "ticketId", ticket.ID, "from", previous, "to", ticket.Status)
	}
	return ticket, nil
}

func (s *Service) GetTicket(ctx context.Context, id string) (domain.Ticket, error) {
	return s.repo.FindTicket(ctx, id, false)
}

func (s *Service) ListTickets(ctx context.Context, f domain.TicketFilter) ([]domain.Ticket, int64, error) {
	f.CustomerID = domain.CanonicalCustomerID(f.CustomerID)
	return s.repo.ListTickets(ctx, f)
}
