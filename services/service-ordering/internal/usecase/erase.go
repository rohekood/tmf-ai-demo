package usecase

import (
	"context"
	"strings"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
)

// ServiceName is the service as the erasure confirmation names it.
const ServiceName = "service-ordering"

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

// EraseCustomer implements ports.ErasureUseCase, PERSONAL_DATA.md 4.3 to 4.10 for service orders:
// one transaction, as the system user whatever user the message carried, anonymises the customer's
// orders, redacts the audit rows, scrubs the outbox rows, writes the tombstone ledger and queues the
// confirmation in the outbox. A second delivery finds nothing and reports nothing_found.
func (u *EraseCustomer) EraseCustomer(ctx context.Context, customerID string) error {
	raw := strings.TrimSpace(customerID)
	customerID = domain.CanonicalCustomerID(customerID)
	ids := []string{customerID}
	if raw != customerID {
		ids = append(ids, raw)
	}
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, systemUser)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUser, "")
	return u.tm.Run(ctx, func(ctx context.Context) error {
		res, err := u.store.Erase(ctx, ids, erasure.NewTombstoneID())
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
