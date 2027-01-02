package usecase

import (
	"context"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
)

// ServiceName is the service as the erasure confirmation names it.
const ServiceName = "assurance"

// systemUser is the audit identity of the erase (PERSONAL_DATA.md 4.8): a self-service deletion
// carries the customer's own id, which must not name the rows the erase writes itself.
var systemUser = audituser.SystemUser(ServiceName)

// EraseCustomer is the use case of evt.customer.deleted (docs/architecture/PERSONAL_DATA.md 4).
type EraseCustomer struct {
	store ports.ErasureStore
	tm    ports.TransactionManager
	keys  *erasure.Keys
	now   func() time.Time
}

var _ ports.ErasureUseCase = (*EraseCustomer)(nil)

// NewEraseCustomer wires the use case.
func NewEraseCustomer(store ports.ErasureStore, tm ports.TransactionManager, keys *erasure.Keys, now func() time.Time) *EraseCustomer {
	return &EraseCustomer{store: store, tm: tm, keys: keys, now: now}
}

// EraseCustomer implements ports.ErasureUseCase, PERSONAL_DATA.md 4.3 to 4.10 for the tickets, in one
// transaction: the customer's lock is taken (a ticket racing the erase either commits first and is
// then erased, or sees the ledger), the outbox rows naming the customer are scrubbed, the tickets lose
// their free text and customer link (they stay as operational records), the audit rows are redacted,
// the tombstone ledger gets the customer and the confirmation is queued in the outbox. It commits
// or nothing of it does; a failure returns the error and the message is redelivered, and a second
// run changes nothing and confirms again. The erase runs as the system user whatever user the
// message carried.
func (u *EraseCustomer) EraseCustomer(ctx context.Context, customerID string) error {
	customerID = domain.CanonicalCustomerID(customerID)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, systemUser)
	return u.tm.Run(ctx, func(ctx context.Context) error {
		if err := u.store.LockCustomer(ctx, customerID); err != nil {
			return err
		}
		res, err := u.store.Anonymise(ctx, customerID, erasure.NewTombstoneID())
		if err != nil {
			return err
		}
		if err := u.store.RecordErased(ctx, customerID); err != nil {
			return err
		}
		outcome := erasure.OutcomeNothingFound
		if res.Found() {
			outcome = erasure.OutcomeErased
		}
		c, err := erasure.NewConfirmation(u.keys, ServiceName, customerID, outcome, u.now(), res.Counts())
		if err != nil {
			return err
		}
		return u.store.QueueConfirmation(ctx, c)
	})
}
