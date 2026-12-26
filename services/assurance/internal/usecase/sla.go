package usecase

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
)

// breachBatch bounds the tickets handled per call; the rest wait for the next tick.
const breachBatch = 100

var _ ports.SLAMonitor = (*Service)(nil)

// BreachOverdue marks every open ticket whose due date passed as breached and records
// evt.troubleticket.sla.breached in the same transaction. It is safe against a status change and a
// second replica: each ticket is locked FOR UPDATE SKIP LOCKED and re-checked, so a resolution
// that holds the row wins (a resolved ticket never breaches) and a row another replica holds is
// left to it, and a ticket already marked is not selected again, so the event is published once.
func (s *Service) BreachOverdue(ctx context.Context) (int, error) {
	now := s.now()
	ids, err := s.repo.ListOverdue(ctx, now, breachBatch)
	if err != nil {
		return 0, err
	}
	breached := 0
	var firstErr error
	for _, id := range ids {
		done, err := s.breach(ctx, id, now)
		if err != nil {
			slog.ErrorContext(ctx, "failed to mark a ticket SLA breached", "ticketId", id, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if done {
			breached++
		}
	}
	return breached, firstErr
}

// breach marks one ticket under its row lock when it is still overdue.
func (s *Service) breach(ctx context.Context, id string, now time.Time) (bool, error) {
	done := false
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		ticket, err := s.repo.LockOverdue(ctx, id, now)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if !ticket.MarkBreached(now) {
			return nil
		}
		if err := s.repo.SaveBreach(ctx, ticket); err != nil {
			return err
		}
		if err := s.pub.PublishSLABreached(ctx, ticket); err != nil {
			return err
		}
		slog.WarnContext(ctx, "trouble ticket breached its SLA", "ticketId", ticket.ID, "severity", ticket.Severity,
			"ticketType", ticket.TicketType, "expectedResolutionDate", ticket.ExpectedResolutionDate)
		done = true
		return nil
	})
	return done, err
}
