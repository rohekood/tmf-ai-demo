package usecase

import (
	"context"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/agreement/internal/core/domain"
	"tmf/services/agreement/internal/core/ports"
)

// serviceName is the service as the erasure confirmation names it.
const serviceName = "agreement"

// Confirmations publishes the confirmation of an erase (erasure.ConfirmationPublisher).
type Confirmations interface {
	Publish(ctx context.Context, c erasure.Confirmation) error
}

// EraseCustomer is the use case of evt.customer.deleted (docs/architecture/PERSONAL_DATA.md 4).
type EraseCustomer struct {
	store         ports.ErasureStore
	keys          *erasure.Keys
	confirmations Confirmations
	now           func() time.Time
}

// NewEraseCustomer wires the use case. keys turn the customer id into the customer_ref of the
// confirmation, which goes out through confirmations after the erase committed, and again on every
// redelivery (the service has no outbox, so there is no row to publish it from).
func NewEraseCustomer(store ports.ErasureStore, keys *erasure.Keys, confirmations Confirmations, now func() time.Time) *EraseCustomer {
	return &EraseCustomer{store: store, keys: keys, confirmations: confirmations, now: now}
}

// EraseCustomer implements ports.ErasureUseCase. The outcome is erased when an agreement was
// anonymised, otherwise nothing_found; an agreement is never deleted here (it is kept for its legal
// period, PERSONAL_DATA.md 4.7), but its personal data is gone, which is the outcome erased. A failed
// publish is returned, so the message is redelivered and the (idempotent) erase confirms again.
func (u *EraseCustomer) EraseCustomer(ctx context.Context, customerID string) error {
	customerID = domain.CanonicalCustomerID(customerID)
	res, err := u.store.EraseCustomer(ctx, customerID)
	if err != nil {
		return err
	}
	outcome := erasure.OutcomeNothingFound
	if res.Found() {
		outcome = erasure.OutcomeErased
	}
	c, err := erasure.NewConfirmation(u.keys, serviceName, customerID, outcome, u.now(), map[string]int64{
		"agreements":           res.Agreements,
		"audit.logged_actions": res.AuditRows,
	})
	if err != nil {
		return err
	}
	return u.confirmations.Publish(ctx, c)
}
