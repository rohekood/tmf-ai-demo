package privacy

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	kit "tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/customer-management/internal/domain"
)

// ConfirmationHandler consumes evt.privacy.customer.erased (queue
// q.customer.management.erasure.confirmations): it validates the body (a malformed one is dead-lettered
// without retries), records the service's confirmation on the customer's request and completes the
// request when every expected service has confirmed. A redelivery is a no-op; a confirmation for a
// customer the ledger does not know (a request from before the ledger, or one a restore rolled back)
// is acknowledged and logged, never retried.
func (s *Service) ConfirmationHandler() rabbitmq.ConsumerHandler {
	return func(ctx context.Context, payload []byte) error {
		var c kit.Confirmation
		if err := json.Unmarshal(payload, &c); err != nil {
			return rabbitmq.Permanent(fmt.Errorf("erasure confirmation body: %w", err))
		}
		if err := c.Validate(); err != nil {
			return rabbitmq.Permanent(err)
		}
		return s.Confirm(ctx, c)
	}
}

// Confirm records one confirmation.
func (s *Service) Confirm(ctx context.Context, c kit.Confirmation) error {
	ctx = withUser(ctx, s.cfg.SystemUser)
	var found, completed bool
	err := s.tm.RunInTransaction(ctx, func(ctx context.Context) error {
		var err error
		found, completed, err = s.store.AddConfirmation(ctx, c.CustomerRef, c.Service, domain.ErasureConfirmation{
			Outcome: string(c.Outcome), ErasedAt: c.ErasedAt, ReceivedAt: s.now(),
		})
		return err
	})
	switch {
	case err != nil:
		return err
	case !found:
		slog.Warn("erasure confirmation for a customer with no request", "customer_ref", c.CustomerRef, "service", c.Service)
	case completed:
		slog.Info("erasure complete: every expected service confirmed", "customer_ref", c.CustomerRef)
	default:
		slog.Info("erasure confirmation recorded", "customer_ref", c.CustomerRef, "service", c.Service, "outcome", c.Outcome)
	}
	return nil
}
