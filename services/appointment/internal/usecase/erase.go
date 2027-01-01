package usecase

import (
	"context"
	"errors"
	"fmt"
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
	// margin is the time one more cancel needs, see CancelMargin.
	margin time.Duration
}

var _ ports.ErasureUseCase = (*EraseCustomer)(nil)

// NewEraseCustomer wires the use case. cancel is the scheduling use case: a visit of the customer that
// has not happened yet is called off, with the withdrawal of its dispatch from the field workforce
// system (the Workforce port), before the rows are anonymised.
func NewEraseCustomer(store ports.ErasureStore, tm ports.TransactionManager, cancel ports.AppointmentCanceller, keys *erasure.Keys, now func() time.Time) *EraseCustomer {
	return &EraseCustomer{store: store, tm: tm, cancel: cancel, keys: keys, now: now, margin: CancelMargin(DefaultWorkforceTimeout)}
}

// WithWorkforceTimeout sets the workforce timeout the service runs with (APPOINTMENT_WFM_TIMEOUT), so
// the time phase 1 keeps for one more cancel follows it (CancelMargin). It returns the use case.
func (u *EraseCustomer) WithWorkforceTimeout(d time.Duration) *EraseCustomer {
	u.margin = CancelMargin(d)
	return u
}

// ErrLiveVisitAppeared is returned, and the message retried, when a visit of the customer was booked
// after the erase cancelled the live ones and before it took the customer's lock: its dispatch is
// not withdrawn yet, so the erase does not anonymise it. The retry cancels it. Booking a visit for a
// customer whose deletion is in flight is the only way to get here.
var ErrLiveVisitAppeared = errors.New("a visit of the customer was booked during the erase")

// EraseCustomer implements ports.ErasureUseCase, PERSONAL_DATA.md 4.3 to 4.10 and 4.6 for appointments,
// in two phases:
//
//  1. every confirmed appointment of the customer is cancelled (work order, slot and dispatch at the
//     workforce system), since a visit to a customer who no longer exists cannot happen. Each is its
//     own transaction (Scheduling.CancelForErasure), outside the erase transaction: a call to the workforce
//     system may take up to the workforce timeout (5 s) and a customer with several live visits, or a
//     slow provider, would otherwise hold the erase transaction (and the customer's lock) past the
//     consumer's message timeout and roll the whole erase back, over and over. Done this way, what is
//     cancelled stays cancelled and a retry carries on with the rest, so the erase converges;
//  2. one transaction: the customer's lock is taken (a booking racing the erase either commits first
//     and is then cancelled by a retry, see ErrLiveVisitAppeared, or sees the ledger and books
//     nothing), the outbox rows naming the customer are scrubbed, the customer, order and place links
//     of the appointments and work orders are removed (the slot stays as an anonymous booking), the
//     audit rows are redacted, the tombstone ledger gets the customer and the confirmation is queued
//     in the outbox.
//
// Phase 2 commits or nothing of it does. A failure of either phase returns the error and the message
// is redelivered; both phases are idempotent (a cancelled visit is not live, and CancelDispatch is
// idempotent by work order id, wfm.md s.3), including the window where the workforce system
// withdrew a job but its transaction did not commit: the visit is still confirmed and the retry
// withdraws it again. The cancelled count of the confirmation is read from the database by Anonymise
// (every visit the erase cancelled, in whichever delivery). Before phase 1 the customer is written to the
// ledger (markErasing) so no booking is accepted while the erase is in flight, and phase 1 stops
// with ErrDeliveryBudget rather than start a cancel the delivery cannot finish. The erase runs as the system user whatever user the message carried.
func (u *EraseCustomer) EraseCustomer(ctx context.Context, customerID string) error {
	customerID = domain.CanonicalCustomerID(customerID)
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, systemUser)
	if err := u.markErasing(ctx, customerID); err != nil {
		return err
	}
	completed, err := u.cancelLive(ctx, customerID)
	if err != nil {
		return err
	}
	return u.tm.Run(ctx, func(ctx context.Context) error {
		if err := u.store.LockCustomer(ctx, customerID); err != nil {
			return err
		}
		left, err := u.store.LiveAppointmentIDs(ctx, customerID)
		if err != nil {
			return err
		}
		for _, id := range left {
			if !completed[id] {
				return fmt.Errorf("%w: appointment %s", ErrLiveVisitAppeared, id)
			}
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

// markErasing writes the customer to the tombstone ledger in a transaction of its own, before
// anything is cancelled: Book reads the ledger under the customer's lock, so from here on a booking
// is refused (customerErased) and the set of live visits can only shrink. Without it a customer who
// kept booking during the erase made every delivery fail with ErrLiveVisitAppeared until the message
// reached the dead-letter queue. The ledger row outlives a failed erase on purpose: the customer is
// being deleted and the redelivery (or a replay of the dead letter) completes the erase; the
// confirmation is only queued by the delivery that anonymises. RecordErased is idempotent.
func (u *EraseCustomer) markErasing(ctx context.Context, customerID string) error {
	return u.tm.Run(ctx, func(ctx context.Context) error {
		if err := u.store.LockCustomer(ctx, customerID); err != nil {
			return err
		}
		return u.store.RecordErased(ctx, customerID)
	})
}

// ErrDeliveryBudget is returned, and the message retried, when phase 1 stopped before cancelling all
// the visits because the delivery's time ran out: a cancel started with too little time left is cut
// off by the message timeout after CancelDispatch, rolls back and is redone. Every delivery cancels
// at least one visit, so the retries make progress.
var ErrDeliveryBudget = errors.New("the delivery ran out of time before all visits were cancelled")

// transactionSlack is added to the workforce timeout for the cancel's own transaction.
const transactionSlack = time.Second

// CancelMargin is the time one more cancel needs: the workforce timeout and a second for the
// transaction (6 s with the default 5 s). Phase 1 starts no cancel with less left of the delivery's
// deadline. It is derived from the configured timeout, never a constant of its own, so raising
// APPOINTMENT_WFM_TIMEOUT cannot leave phase 1 starting cancels that the message timeout cuts off.
func CancelMargin(workforceTimeout time.Duration) time.Duration {
	return workforceTimeout + transactionSlack
}

// cancelLive cancels the customer's confirmed appointments, each in its own transaction, and returns
// which it left: one whose work order is already completed cannot be cancelled (the installation
// happened), it stays and is anonymised like the finished ones. It stops with ErrDeliveryBudget when
// the deadline of ctx leaves less than the cancel margin for the next cancel.
func (u *EraseCustomer) cancelLive(ctx context.Context, customerID string) (map[string]bool, error) {
	ids, err := u.store.LiveAppointmentIDs(ctx, customerID)
	if err != nil {
		return nil, err
	}
	completed := map[string]bool{}
	for i, id := range ids {
		if deadline, ok := ctx.Deadline(); ok && i > 0 && time.Until(deadline) < u.margin {
			return nil, fmt.Errorf("%w: %d visits left", ErrDeliveryBudget, len(ids)-i)
		}
		_, err := u.cancel.CancelForErasure(ctx, id)
		if errors.Is(err, domain.ErrInvalidTransition) {
			slog.WarnContext(ctx, "appointment of an erased customer is already completed and stays", "appointmentId", id)
			completed[id] = true
			continue
		}
		if err != nil {
			return nil, err
		}
	}
	return completed, nil
}
