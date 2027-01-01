package usecase

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/service-ordering/internal/core/domain"
)

// RetryCompensations sends again the compensating deactivations that Service Activation did not
// answer within timeout: the command or its result may have been lost, and until it is answered the
// configuration of a late activation is still on the network. Each is sent at most
// domain.MaxCompensationAttempts times, under the same externalId (Service Activation answers a key
// once, so a send that was not lost is harmless); one still unanswered a timeout after the last
// send is abandoned and alerted (raiseCompensation). Each compensation is handled under its row lock
// and re-checked, so an answer, a second replica and the next tick take turns. An error on one is
// logged and the rest are tried; the first is returned.
func (s *Service) RetryCompensations(ctx context.Context, timeout time.Duration) (int, int, error) {
	ids, err := s.repo.ListStaleCompensations(ctx, s.now().Add(-timeout), expireBatch)
	if err != nil {
		return 0, 0, err
	}
	retried, abandoned := 0, 0
	var firstErr error
	for _, id := range ids {
		outcome, err := s.retryCompensation(ctx, id, timeout)
		if err != nil {
			slog.ErrorContext(ctx, "failed to retry a compensating deactivation", "externalId", id, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		switch outcome {
		case domain.CompensationRequested:
			retried++
		case domain.CompensationAbandoned:
			abandoned++
		}
	}
	return retried, abandoned, firstErr
}

// retryCompensation resends or abandons one compensation and returns CompensationRequested for a
// resend, CompensationAbandoned for an abandon and "" when it was settled or answered meanwhile.
func (s *Service) retryCompensation(ctx context.Context, id string, timeout time.Duration) (string, error) {
	outcome := ""
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		c, err := s.repo.FindCompensation(ctx, id, true)
		if err != nil {
			return err
		}
		now := s.now()
		if c.State != domain.CompensationRequested || !c.UpdatedAt.Before(now.Add(-timeout)) {
			return nil
		}
		if c.Attempts >= domain.MaxCompensationAttempts {
			c.State, c.UpdatedAt = domain.CompensationAbandoned, now
			c.Reason = fmt.Sprintf("service activation gave no result after %d attempts", c.Attempts)
			if err := s.repo.SaveCompensation(ctx, c); err != nil {
				return err
			}
			outcome = domain.CompensationAbandoned
			return s.raiseCompensation(ctx, c, "the compensating deactivation was never answered, the configuration stays on the network")
		}
		act, err := s.repo.FindActivation(ctx, c.ActivationExternalID)
		if err != nil {
			return err
		}
		c.Attempts, c.UpdatedAt = c.Attempts+1, now
		if err := s.repo.SaveCompensation(ctx, c); err != nil {
			return err
		}
		slog.WarnContext(ctx, "the compensating deactivation got no result, it is sent again",
			"externalId", c.ExternalID, "serviceOrderId", c.ServiceOrderID, "attempt", c.Attempts)
		outcome = domain.CompensationRequested
		return s.pub.PublishDeactivationCreate(ctx, domain.PlanCompensation(act, now))
	})
	return outcome, err
}
