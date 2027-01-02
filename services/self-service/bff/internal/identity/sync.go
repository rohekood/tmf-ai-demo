package identity

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
)

// CustomerDeletedEvent is the event that means: erase this customer everywhere
// (docs/architecture/PERSONAL_DATA.md 4.2).
const CustomerDeletedEvent = "evt.customer.deleted"

// Retry policy of the write after provisioning: the provision request has already answered, so the
// write is retried in the background with a doubling delay (1s, 2s, 4s, 8s) and then given up with
// an error log; the next login's provisioning call writes it again (it is idempotent).
const (
	defaultAttempts = 5
	defaultBackoff  = time.Second
)

// Syncer keeps the identity provider's app_metadata in step with customer-management: it writes the
// customer id after provisioning (retried) and clears it on erasure (the consumer retries).
type Syncer struct {
	provider Provider
	attempts int
	backoff  time.Duration
	ctx      context.Context
	cancel   context.CancelFunc
	wg       sync.WaitGroup
}

// NewSyncer returns a Syncer on provider. Close stops its background writes.
func NewSyncer(provider Provider) *Syncer {
	ctx, cancel := context.WithCancel(context.Background())
	return &Syncer{provider: provider, attempts: defaultAttempts, backoff: defaultBackoff, ctx: ctx, cancel: cancel}
}

// CustomerProvisioned writes app_metadata.customer_id for the user in the background and returns at
// once: a failure never fails the provision. Failures are retried and logged with the customer id
// only, never the email. An empty user or customer id (a token without sub) is logged and skipped.
func (s *Syncer) CustomerProvisioned(userID, customerID string) {
	if userID == "" || customerID == "" {
		slog.Warn("identity: customer id not written to the identity provider: no user or no customer id")
		return
	}
	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		s.write(userID, customerID)
	}()
}

func (s *Syncer) write(userID, customerID string) {
	delay := s.backoff
	for attempt := 1; ; attempt++ {
		err := s.provider.SetCustomerID(s.ctx, userID, customerID)
		if err == nil {
			return
		}
		if attempt == s.attempts || s.ctx.Err() != nil {
			slog.Error("identity: writing app_metadata.customer_id failed, giving up", "customer_id", customerID, "attempts", attempt, "error", err)
			return
		}
		slog.Warn("identity: writing app_metadata.customer_id failed, will retry", "customer_id", customerID, "attempt", attempt, "error", err)
		select {
		case <-time.After(delay):
		case <-s.ctx.Done():
			return
		}
		delay *= 2
	}
}

// Wait blocks until every background write has finished or been given up.
func (s *Syncer) Wait() { s.wg.Wait() }

// Close cancels the background writes and waits for them.
func (s *Syncer) Close() {
	s.cancel()
	s.wg.Wait()
}

// EraseCustomer clears the customer id (and sets customer_erased) on the customer's users. Idempotent.
func (s *Syncer) EraseCustomer(ctx context.Context, customerID string) error {
	return s.provider.ClearCustomerID(ctx, customerID)
}

// Bind subscribes the erasure handler to evt.customer.deleted: a malformed body is dead-lettered, a
// failed write is retried by the consumer, and only a done write is acknowledged.
func (s *Syncer) Bind(consumer rabbitmq.Consumer) error {
	if err := consumer.Subscribe(CustomerDeletedEvent, erasure.Handler(s.EraseCustomer)); err != nil {
		return fmt.Errorf("failed to bind %s: %w", CustomerDeletedEvent, err)
	}
	return nil
}
