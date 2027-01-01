package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// Defaults of the collection worker's claims.
const (
	// DefaultCollectionLease is how long a claimed collection belongs to the worker that took it:
	// longer than a charge takes (Account Payment bounds its gateway call at 10 seconds and this
	// service its request at 15), so a live worker is never taken over; a dead one is after it.
	DefaultCollectionLease = 2 * time.Minute
	// DefaultCollectionBatch is how many collections one pass claims.
	DefaultCollectionBatch = 20
)

// WithCollector sets what charges a bill (Account Payment's collection of a bill with the payment
// method on file) and the lease and batch of the collection worker's claims; CollectDue needs it.
func (s *Service) WithCollector(c ports.PaymentCollector) *Service {
	s.col = c
	return s
}

// WithCollectionClaims overrides DefaultCollectionLease and DefaultCollectionBatch (a test shortens
// the lease to watch a dead worker's row being taken over).
func (s *Service) WithCollectionClaims(lease time.Duration, batch int) *Service {
	s.lease, s.batch = lease, batch
	return s
}

// WithCollectionBackoff overrides domain.CollectionBackoff, the wait before a failed attempt is
// tried again (a test makes it short).
func (s *Service) WithCollectionBackoff(f func(attempt int) time.Duration) *Service {
	s.backoff = f
	return s
}

// CollectDue is one pass of the collection worker: it claims the collections that are due and works
// each one, independently (a failure of one never stops the others), and returns how many it
// claimed. Every replica may run it at any time: the claim takes rows FOR UPDATE SKIP LOCKED and
// leases them, the collection's row is the bill's one state machine, and Account Payment charges
// once per bill key, so a bill is charged exactly once (design: ARCHITECTURE.md s.4b).
func (s *Service) CollectDue(ctx context.Context) (int, error) {
	var claimed []domain.Collection
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		claimed, err = s.repo.ClaimCollections(ctx, s.now(), s.lease, s.batch)
		return err
	})
	if err != nil {
		return 0, err
	}
	for _, c := range claimed {
		if err := s.collect(ctx, c); err != nil {
			slog.ErrorContext(ctx, "bill collection step failed: the lease runs out and the collection is claimed again",
				"billId", c.BillID, "billingAccountId", c.BillingAccountID, "state", c.State, "attempt", c.Attempts, "error", err)
		}
	}
	return len(claimed), nil
}

var (
	fromCollecting = []string{domain.CollectionCollecting}
	fromCharged    = []string{domain.CollectionCharged}
)

// move applies a collection update that only the claim holder's state may make; false means the
// collection moved on (another worker finished it) and this worker stops.
func (s *Service) move(ctx context.Context, c domain.Collection, from []string, u domain.CollectionUpdate) (bool, error) {
	var moved bool
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		moved, err = s.repo.UpdateCollection(ctx, c.BillID, from, u, s.now())
		return err
	})
	if err == nil && !moved {
		slog.WarnContext(ctx, "bill collection already moved on: another worker finished it", "billId", c.BillID, "wanted", u.State)
	}
	return moved, err
}

// collect works one claimed collection to its next resting state.
//
// Every attempt, the first or a retry, starts from what the books say now, never from what an
// earlier attempt saw: a retry follows a backoff of up to an hour or a lease that ran out, and a
// manual payment, a credit or a carried-credit allocation can have changed what the bill owes in
// between. In order:
//
//  1. Account Payment's payment of the bill's key (domain.CollectionKey) is looked for in the
//     account's payments. A payment that exists is what an earlier attempt captured (or was
//     refused) whose answer was lost: it is adopted (settled, or recorded as failed) and the
//     gateway is not asked again, whatever the bill owes now.
//  2. Otherwise the amount due is read again: nothing due is a terminal notDue (no charge); any
//     other amount is fixed on the row and charged.
//
// The key is always bill-<id> and is never replaced by a new one for a changed amount. A re-fixed
// amount is only ever charged after step 1 found no payment under the key, and the one thing step 1
// cannot see is a capture that the gateway made and Account Payment crashed before storing. A fresh
// key there would charge the bill a second time with nothing to stop it; the same key makes the
// gateway (and Account Payment) refuse the different amount (idempotencyKeyReused, recorded as the
// failure collectionRejected for an operator), so the one case that cannot be proven is failed
// closed instead of charged twice.
func (s *Service) collect(ctx context.Context, c domain.Collection) error {
	if c.State == domain.CollectionCharged {
		return s.settle(ctx, c)
	}
	payments, err := s.pay.Payments(ctx, c.BillingAccountID)
	switch {
	case errors.Is(err, domain.ErrPaymentsUnavailable):
		return s.retryLater(ctx, c, err)
	case err != nil:
		return err
	}
	if p, ok := domain.CollectionPayment(payments, c.BillID); ok {
		return s.adopt(ctx, c, p)
	}
	due, currency, issued, err := s.amountDue(ctx, c, payments)
	switch {
	case err != nil:
		return err
	case due <= 0:
		_, err := s.move(ctx, c, fromCollecting, domain.CollectionUpdate{State: domain.CollectionNotDue})
		return err
	case due != c.Amount || currency != c.Currency:
		if c.Amount > 0 {
			slog.InfoContext(ctx, "bill collection: the amount due changed since the earlier attempt, nothing was captured under the bill's key: it is charged as it is now",
				"billId", c.BillID, "fixedMinor", c.Amount, "dueMinor", due, "currency", currency)
		}
		moved, err := s.move(ctx, c, fromCollecting, domain.CollectionUpdate{State: domain.CollectionCollecting, Amount: due, Currency: currency})
		if err != nil || !moved {
			return err
		}
		c.Amount, c.Currency = due, currency
	}
	res, err := s.col.Collect(ctx, domain.CollectionCharge{CustomerID: c.BillingAccountID, BillID: c.BillID, Currency: c.Currency, Amount: c.Amount, BillIssuedAt: issued})
	switch {
	case err != nil:
		// A charge that could not be answered may or may not have happened: it is asked again with
		// the same bill key, and Account Payment answers the first result.
		return s.retryLater(ctx, c, err)
	case res.NotCharged:
		// No consent covers the bill: nothing was charged and nothing will be. Not a failure, so it
		// is not logged as one; the reason is on the bill's collection.
		slog.InfoContext(ctx, "bill not collected: the customer has no consent to recurring charges that covers the bill",
			"billId", c.BillID, "billingAccountId", c.BillingAccountID, "reason", res.Reason)
		_, err := s.move(ctx, c, fromCollecting, domain.CollectionUpdate{State: domain.CollectionSkipped, FailureReason: res.Reason})
		return err
	case res.Paid:
		moved, err := s.move(ctx, c, fromCollecting, domain.CollectionUpdate{State: domain.CollectionCharged, PaymentID: res.PaymentID})
		if err != nil || !moved {
			return err
		}
		c.State, c.PaymentID = domain.CollectionCharged, res.PaymentID
		return s.settle(ctx, c)
	}
	slog.WarnContext(ctx, "bill collection failed: the charge was refused", "billId", c.BillID, "billingAccountId", c.BillingAccountID,
		"reason", res.Reason, "amountMinor", c.Amount, "currency", c.Currency)
	_, err = s.move(ctx, c, fromCollecting, domain.CollectionUpdate{State: domain.CollectionFailed, FailureReason: res.Reason})
	return err
}

// amountDue is what the bill asks now (and when the bill was issued, which Account Payment needs to
// check the customer's consent), after the later payments among the account's payments are
// allocated: read under the account's lock, the lock a bill run and a payment allocation take, so
// the amount is what the books say at that moment.
func (s *Service) amountDue(ctx context.Context, c domain.Collection, payments []domain.Payment) (int64, string, time.Time, error) {
	var due int64
	var currency string
	var issued time.Time
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		if err := s.repo.LockAccount(ctx, c.BillingAccountID); err != nil {
			return err
		}
		if _, err := s.allocateLater(ctx, c.BillingAccountID, payments, s.now()); err != nil {
			return err
		}
		b, err := s.repo.GetBill(ctx, c.BillID)
		if err != nil {
			return err
		}
		due, currency, issued = b.AmountDue(), b.Currency, b.BillDate
		return nil
	})
	return due, currency, issued, err
}

// adopt settles a collection whose payment Account Payment already holds under the bill's key (the
// earlier attempt reached it, and only its answer was lost): captured money is recorded and
// allocated, a refusal is recorded as the bill's failure. The gateway is not asked again.
func (s *Service) adopt(ctx context.Context, c domain.Collection, p domain.Payment) error {
	switch p.Status {
	case domain.PaymentDone, domain.PaymentRefunded, domain.PaymentVoided:
		moved, err := s.move(ctx, c, fromCollecting, domain.CollectionUpdate{
			State: domain.CollectionCharged, PaymentID: p.ID, Amount: p.Amount, Currency: p.Currency})
		if err != nil || !moved {
			return err
		}
		c.State, c.PaymentID, c.Amount, c.Currency = domain.CollectionCharged, p.ID, p.Amount, p.Currency
		slog.InfoContext(ctx, "bill collection: the bill's payment already exists at Account Payment: it is settled, not charged again",
			"billId", c.BillID, "paymentId", p.ID, "amountMinor", p.Amount, "currency", p.Currency)
		return s.settle(ctx, c)
	case domain.PaymentDeclined:
		_, err := s.move(ctx, c, fromCollecting, domain.CollectionUpdate{State: domain.CollectionFailed, FailureReason: domain.CollectDeclined})
		return err
	}
	return s.retryLater(ctx, c, fmt.Errorf("the bill's payment %s has the status %q", p.ID, p.Status))
}

// retryLater puts the collection back to pending after the attempt that failed with err, to be
// tried again after the backoff, or, when the attempts are used up, records the failure on the bill.
func (s *Service) retryLater(ctx context.Context, c domain.Collection, cause error) error {
	msg := cause.Error()
	if len(msg) > maxLastError {
		msg = msg[:maxLastError]
	}
	if c.Attempts >= domain.MaxCollectionAttempts {
		slog.ErrorContext(ctx, "bill collection failed: Account Payment could not be reached on every attempt",
			"billId", c.BillID, "billingAccountId", c.BillingAccountID, "attempts", c.Attempts, "error", cause)
		_, err := s.move(ctx, c, fromCollecting, domain.CollectionUpdate{State: domain.CollectionFailed, FailureReason: domain.CollectUnavailable, LastError: msg})
		return err
	}
	slog.WarnContext(ctx, "bill collection will be retried", "billId", c.BillID, "billingAccountId", c.BillingAccountID,
		"attempt", c.Attempts, "error", cause)
	_, err := s.move(ctx, c, fromCollecting, domain.CollectionUpdate{
		State: domain.CollectionPending, LastError: msg, NextAttemptAt: s.now().Add(s.backoff(c.Attempts)),
	})
	return err
}

// maxLastError bounds the transient error kept on the row.
const maxLastError = 500

// settle allocates the captured payment to the bill (the account's payments are read and every later
// payment that names a bill is allocated, once per payment id) and records the collection as
// collected. An allocation that fails leaves the row charged: its lease runs out and it is claimed
// again, which only repeats the allocation (never the charge).
func (s *Service) settle(ctx context.Context, c domain.Collection) error {
	res, err := s.AllocatePayments(ctx, c.BillingAccountID)
	if err != nil {
		return err
	}
	if len(res.Allocated) == 0 {
		// Allocated by a bill run or another worker first (or skipped, which AllocatePayments logged).
		slog.InfoContext(ctx, "bill collection: nothing left to allocate", "billId", c.BillID, "paymentId", c.PaymentID)
	}
	_, err = s.move(ctx, c, fromCharged, domain.CollectionUpdate{State: domain.CollectionCollected})
	if err == nil {
		slog.InfoContext(ctx, "bill collected", "billId", c.BillID, "billingAccountId", c.BillingAccountID, "paymentId", c.PaymentID,
			"amountMinor", c.Amount, "currency", c.Currency)
	}
	return err
}
