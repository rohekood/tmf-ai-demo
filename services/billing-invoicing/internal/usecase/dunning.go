package usecase

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// WithDunning sets what finds and works the overdue bills (DunningPass needs it): the schedule, the
// store of the overdue records and the publisher of their events.
func (s *Service) WithDunning(p domain.DunningPolicy, repo ports.DunningRepository, pub ports.DunningPublisher) *Service {
	s.dunPolicy, s.dun, s.dunPub = p, repo, pub
	return s
}

// DunningPass is one pass of the dunning worker: it records the bills that became overdue (and
// publishes evt.bill.overdue once each), then works every open case by the schedule: resolves the
// ones that owe nothing any more, reopens the resolved ones that owe money again, publishes the
// reminder that is due and asks for the suspension that is due. It returns how many cases it moved.
// Each move is one guarded write and its event in one transaction, so a replica that lost the race
// changes and publishes nothing and a bill is told of once per step however many replicas run.
// A failure of one case is logged and never stops the others; the next pass tries again.
func (s *Service) DunningPass(ctx context.Context) (int, error) {
	now := s.now()
	fresh, err := s.dun.NewOverdue(ctx, s.dunPolicy.BilledBefore(now), s.batch)
	if err != nil {
		return 0, err
	}
	open, err := s.dun.OpenCases(ctx)
	if err != nil {
		return 0, err
	}
	moved := 0
	for _, c := range fresh {
		c.OverdueAt = s.dunPolicy.OverdueAt(c.BillDate)
		ok, err := s.dunningMove(ctx, c, func(ctx context.Context) (bool, domain.DunningEvent, error) {
			ok, err := s.dun.StartDunning(ctx, c, now)
			return ok, c.Event(domain.DunningEventOverdue, now), err
		})
		moved += s.count(ctx, c, ok, err)
	}
	for _, c := range open {
		for _, step := range s.dunPolicy.Plan(c, now) {
			ok, err := s.dunningMove(ctx, c, s.step(c, step, now))
			moved += s.count(ctx, c, ok, err)
		}
	}
	return moved, nil
}

func (s *Service) count(ctx context.Context, c domain.DunningCase, ok bool, err error) int {
	switch {
	case err != nil:
		slog.ErrorContext(ctx, "dunning step failed: the next pass tries again", "billId", c.BillID, "billingAccountId", c.BillingAccountID, "error", err)
	case ok:
		return 1
	}
	return 0
}

// step is the guarded write of a plan step and the event it publishes.
func (s *Service) step(c domain.DunningCase, step domain.DunningStep, now time.Time) func(context.Context) (bool, domain.DunningEvent, error) {
	return func(ctx context.Context) (bool, domain.DunningEvent, error) {
		switch step.Kind {
		case domain.StepReopen:
			ok, err := s.dun.Reopen(ctx, c.BillID, now)
			c.ResolvedAt, c.SuspensionRequestedAt = time.Time{}, time.Time{}
			return ok, c.Event(domain.DunningEventOverdue, now), err
		case domain.StepResolve:
			ok, remaining, err := s.dun.Resolve(ctx, c.BillingAccountID, c.BillID, now)
			e := c.Event(domain.DunningEventResolved, now)
			e.RemainingOverdueBills = remaining
			return ok, e, err
		case domain.StepRemind:
			ok, err := s.dun.RecordReminder(ctx, c.BillID, c.RemindersSent, step.Reminder, now)
			e := c.Event(domain.DunningEventReminder, now)
			e.ReminderNumber = step.Reminder
			return ok, e, err
		default:
			ok, err := s.dun.RequestSuspension(ctx, c.BillID, now)
			return ok, c.Event(domain.DunningEventSuspension, now), err
		}
	}
}

// dunningMove runs a guarded write and, when it took effect, publishes its event in the same
// transaction.
func (s *Service) dunningMove(ctx context.Context, c domain.DunningCase, write func(context.Context) (bool, domain.DunningEvent, error)) (bool, error) {
	var moved bool
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		ok, evt, err := write(ctx)
		if err != nil || !ok {
			return err
		}
		moved = true
		return s.dunPub.PublishDunning(ctx, evt)
	})
	return moved && err == nil, err
}
