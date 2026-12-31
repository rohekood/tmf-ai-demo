package usecase

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"tmf/pkg/audituser"
	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
)

// ServiceName is the service as the erasure confirmation names it.
const ServiceName = "appointment"

// systemUser is the audit identity of the erase (PERSONAL_DATA.md 4.8): a self-service deletion
// carries the customer's own id, which must not name the rows the erase writes itself.
var systemUser = audituser.SystemUser(ServiceName)

// EraseCustomer is the use case of evt.customer.deleted (docs/architecture/PERSONAL_DATA.md 4).
type EraseCustomer struct {
	store  ports.ErasureStore
	tm     ports.TransactionManager
	cancel ports.AppointmentCanceller
	keys   *erasure.Keys
	now    func() time.Time
}

var _ ports.ErasureUseCase = (*EraseCustomer)(nil)

// NewEraseCustomer wires the use case. cancel is the scheduling use case: a visit of the customer that
// has not happened yet is called off, with the withdrawal of its dispatch from the field workforce
// system (the Workforce port), before the rows are anonymised.
func NewEraseCustomer(store ports.ErasureStore, tm ports.TransactionManager, cancel ports.AppointmentCanceller, keys *erasure.Keys, now func() time.Time) *EraseCustomer {
	return &EraseCustomer{store: store, tm: tm, cancel: cancel, keys: keys, now: now}
}

// EraseCustomer implements ports.ErasureUseCase, PERSONAL_DATA.md 4.3 to 4.10 and 4.6 for appointments:
//
//  1. the customer's lock is taken, so a booking racing the erase either commits first (and is erased) or
//     sees the ledger and books nothing;
//  2. every confirmed appointment of the customer is cancelled (work order, slot and dispatch at the
//     workforce system), since a visit to a customer who no longer exists cannot happen;
//  3. the outbox rows naming the customer are scrubbed, the customer, order and place links of the
//     appointments and work orders are removed (the slot stays as an anonymous booking) and the audit
//     rows are redacted;
//  4. the tombstone ledger gets the customer and the confirmation is queued in the outbox.
//
// All of it commits or none of it does. The erase runs as the system user whatever user the
// message carried.
func (u *EraseCustomer) EraseCustomer(ctx context.Context, customerID string) error {
	customerID = domain.CanonicalCustomerID(customerID)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, systemUser)
	return u.tm.Run(ctx, func(ctx context.Context) error {
		if err := u.store.LockCustomer(ctx, customerID); err != nil {
			return err
		}
		cancelled, err := u.cancelLive(ctx, customerID)
		if err != nil {
			return err
		}
		res, err := u.store.Anonymise(ctx, customerID, erasure.NewTombstoneID())
		if err != nil {
			return err
		}
		res.Cancelled = cancelled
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

// cancelLive cancels the customer's confirmed appointments and returns how many it cancelled. One
// whose work order is already completed cannot be cancelled (the installation happened): it stays
// and is anonymised like the finished ones.
func (u *EraseCustomer) cancelLive(ctx context.Context, customerID string) (int64, error) {
	ids, err := u.store.LiveAppointmentIDs(ctx, customerID)
	if err != nil {
		return 0, err
	}
	var n int64
	for _, id := range ids {
		_, err := u.cancel.Cancel(ctx, id)
		if errors.Is(err, domain.ErrInvalidTransition) {
			slog.WarnContext(ctx, "appointment of an erased customer is already completed and stays", "appointmentId", id)
			continue
		}
		if err != nil {
			return 0, err
		}
		n++
	}
	return n, nil
}
