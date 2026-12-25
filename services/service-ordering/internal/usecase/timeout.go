package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
)

// expireBatch bounds the orders handled per call; the rest wait for the next tick.
const expireBatch = 100

var _ ports.FulfilmentTimeout = (*Service)(nil)

// ExpireStale fails every order that has waited for longer than timeout for a resource order's
// answer (measured from the order's start) or for an activation's result (measured from the
// activation's request, which starts after the allocation), with a reason, and releases the resources its resource orders
// hold or will hold (the same release as a REST cancel: cmd.resource.order.cancel per request,
// queued in the transaction of the state change). It returns how many orders it failed; an order
// that fails to be expired is logged and skipped and the first error returned after the rest
// were tried.
//
// It is safe against a late answer, a redelivery and a second replica: each order is locked
// FOR UPDATE SKIP LOCKED and re-checked (still inProgress, still stale, still waiting), so an
// answer or another replica that holds the row wins and the monitor looks again next tick, and
// a completed answer that arrives after the order failed finds its request released and asks for
// it back again (ApplyResourceAnswer).
func (s *Service) ExpireStale(ctx context.Context, timeout time.Duration) (int, error) {
	cutoff := s.now().Add(-timeout)
	ids, err := s.repo.ListInProgressSince(ctx, cutoff, expireBatch)
	if err != nil {
		return 0, err
	}
	expired := 0
	var firstErr error
	for _, id := range ids {
		done, err := s.expire(ctx, id, cutoff, timeout)
		if err != nil {
			slog.ErrorContext(ctx, "failed to time out a service order", "serviceOrderId", id, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if done {
			expired++
		}
	}
	return expired, firstErr
}

// expire fails one order under its row lock when it is still waiting for an answer.
func (s *Service) expire(ctx context.Context, id string, cutoff time.Time, timeout time.Duration) (bool, error) {
	done := false
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		order, err := s.repo.LockInProgressSince(ctx, id, cutoff)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		reqs, err := s.repo.ListRequests(ctx, order.ID)
		if err != nil {
			return err
		}
		acts, err := s.repo.ListActivations(ctx, order.ID)
		if err != nil {
			return err
		}
		reason := ""
		for _, r := range reqs {
			if r.State == domain.RequestRequested {
				reason = fmt.Sprintf("fulfilment timed out: resource allocation gave no answer within %s", timeout)
			}
		}
		for _, a := range acts {
			if a.State == domain.ActivationRequested && a.CreatedAt.Before(cutoff) {
				reason = fmt.Sprintf("fulfilment timed out: service activation gave no result within %s", timeout)
			}
		}
		if reason == "" {
			return nil
		}
		if err := s.move(ctx, order, domain.StateFailed, reason); err != nil {
			return err
		}
		slog.WarnContext(ctx, "service order timed out waiting for resource allocation or service activation",
			"serviceOrderId", order.ID, "externalId", order.ExternalID, "timeout", timeout.String(), "reason", reason)
		done = true
		return nil
	})
	return done, err
}
