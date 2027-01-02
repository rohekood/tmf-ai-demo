package usecase

import (
	"context"
	"log/slog"
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// DefaultDunningPage is how many open cases one read of the dunning store returns.
const DefaultDunningPage = 200

// WithDunning sets what finds and works the overdue bills (DunningPass needs it): the schedule, the
// store of the overdue records and the publisher of their events.
func (s *Service) WithDunning(p domain.DunningPolicy, repo ports.DunningRepository, pub ports.DunningPublisher) *Service {
	s.dunPolicy, s.dun, s.dunPub, s.dunPage = p, repo, pub, DefaultDunningPage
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
	// The open cases come first, a page at a time, so a backlog is never loaded whole and a bill
	// recorded as overdue by this pass is first worked by the next one.
	seen := map[string]struct{}{}
	moved, err := s.workOpenCases(ctx, now, seen)
	if err != nil {
		return moved, err
	}
	fresh, err := s.dun.NewOverdue(ctx, s.dunPolicy.BilledBefore(now), s.batch)
	if err != nil {
		return moved, err
	}
	for _, c := range fresh {
		seen[c.BillID] = struct{}{}
		c.OverdueAt = s.dunPolicy.OverdueAt(c.BillDate)
		ok, err := s.dunningMove(ctx, c, func(ctx context.Context) (bool, domain.DunningEvent, error) {
			ok, err := s.dun.StartDunning(ctx, c, now)
			return ok, c.Event(domain.DunningEventOverdue, now), err
		})
		moved += s.count(ctx, c, ok, err)
	}
	s.forgetUnseen(seen)
	return moved, nil
}

// forgetUnseen drops the failure counts of the bills the pass did not see, so a bill that left the
// open set (paid out of band, say) is not remembered for the life of the process. A bill that is
// new overdue but beyond the batch of this pass also starts its count again; it is seen again soon.
func (s *Service) forgetUnseen(seen map[string]struct{}) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	for id := range s.failing {
		if _, ok := seen[id]; !ok {
			delete(s.failing, id)
		}
	}
}

// workOpenCases plans and moves every open case, one page of dunPage at a time by bill id, and
// notes each bill in seen. The scan always runs to the end of the open set, so the order of the
// pages (bill id, not overdue_at) decides nothing about which bills a pass works.
//
// NOTE: do not cap the work of a pass here without changing the paging: a cap would starve the
// later bill ids, so it must order and page by (overdue_at, bill_id) with an index on them (decision
// of real-dunning-overdue-bills-followups-followups). TestDunningPass_TheOpenCasesScanIsNotCappedPerPass
// guards it.
func (s *Service) workOpenCases(ctx context.Context, now time.Time, seen map[string]struct{}) (int, error) {
	moved, after := 0, ""
	for {
		page, err := s.dun.OpenCases(ctx, after, s.dunPage)
		if err != nil {
			return moved, err
		}
		for _, c := range page {
			seen[c.BillID] = struct{}{}
			for _, step := range s.dunPolicy.Plan(c, now) {
				ok, err := s.dunningMove(ctx, c, s.step(c, step, now))
				moved += s.count(ctx, c, ok, err)
			}
		}
		if len(page) < s.dunPage {
			return moved, nil
		}
		after = page[len(page)-1].BillID
	}
}

// stuckAfter is how many passes in a row a bill's step may fail before it is reported as stuck.
const stuckAfter = 3

// count tells how many moves a step made (1 or 0) and keeps the failures in a row per bill: each
// failure is logged with its count, and from stuckAfter of them in a row it is logged as a stuck
// bill (an alert on that message finds a bill the dunning cannot move), until a step of the bill
// ends without an error.
func (s *Service) count(ctx context.Context, c domain.DunningCase, ok bool, err error) int {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	switch {
	case err != nil:
		if s.failing == nil {
			s.failing = map[string]int{}
		}
		s.failing[c.BillID]++
		n := s.failing[c.BillID]
		msg := "dunning step failed: the next pass tries again"
		if n >= stuckAfter {
			msg = "dunning is stuck on a bill: its step keeps failing"
		}
		slog.ErrorContext(ctx, msg, "billId", c.BillID, "billingAccountId", c.BillingAccountID, "consecutiveFailures", n, "error", err)
	default:
		delete(s.failing, c.BillID)
		if ok {
			return 1
		}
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
