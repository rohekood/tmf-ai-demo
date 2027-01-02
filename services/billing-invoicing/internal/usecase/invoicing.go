// Package usecase implements the Billing and Invoicing use cases.
package usecase

import (
	"context"
	"errors"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/google/uuid"

	"tmf/services/billing-invoicing/internal/core/domain"
	"tmf/services/billing-invoicing/internal/core/ports"
)

// Service implements ports.Invoicing.
type Service struct {
	repo ports.Repository
	tm   ports.TransactionManager
	src  ports.ChargeSource
	pay  ports.PaymentSource
	pub  ports.EventPublisher
	// orders is where a bill run finds the saga of an order completed before it was recorded
	// (WithOrderSource); nil leaves such an order held back.
	orders ports.OrderSource
	// backfillAt is, per account with more unrecorded orders than one run looks up, the last order id
	// the previous run looked up: the next run starts at the first order id after it (a rotation, so
	// orders that never resolve cannot starve the others, and one that does not depend on the list,
	// which shrinks and changes between runs). Per replica, lost on restart.
	backfillMu sync.Mutex
	backfillAt map[string]string
	now        func() time.Time
	// col charges the issued bills (WithCollector); lease and batch are the collection worker's claims.
	col     ports.PaymentCollector
	lease   time.Duration
	batch   int
	backoff func(attempt int) time.Duration
	// dun, dunPub and dunPolicy work the overdue bills (WithDunning).
	dun       ports.DunningRepository
	dunPub    ports.DunningPublisher
	dunPolicy domain.DunningPolicy
	dunPage   int
	// failing counts the passes in a row in which a step of a bill failed (count).
	failMu  sync.Mutex
	failing map[string]int
	// cycle and cycleDay run the bill of each account for the month that ended (WithBillCycle).
	cycle    ports.CycleRepository
	cycleDay int
}

// New returns the service over its repository, transaction manager, charge source, payment source
// and event publisher.
func New(repo ports.Repository, tm ports.TransactionManager, src ports.ChargeSource, pay ports.PaymentSource, pub ports.EventPublisher) *Service {
	return &Service{repo: repo, tm: tm, src: src, pay: pay, pub: pub, now: time.Now, lease: DefaultCollectionLease, batch: DefaultCollectionBatch, backoff: domain.CollectionBackoff, cycleDay: domain.DefaultCycleDay}
}

// WithClock sets the clock the service reads (time.Now by default); main wires a variable so an
// end-to-end test can move the service across billing periods, which a real clock cannot.
func (s *Service) WithClock(now func() time.Time) *Service {
	s.now = now
	return s
}

// WithOrderSource sets where a bill run looks up the checkout saga of an order that has no recorded
// saga (an order completed before Billing consumed evt.order.management.completed). Without one the
// order stays held back until its event is consumed.
func (s *Service) WithOrderSource(o ports.OrderSource) *Service {
	s.orders = o
	return s
}

var _ ports.Invoicing = (*Service)(nil)

// RunBill runs the bill run of one billing account and period. It reads the account's charges from
// Rating, then, in one transaction that holds the account's lock, either returns the bills the
// period already has (a re-run bills nothing) or stores the bills of the charges that are on no
// bill yet, and records evt.bill.issued for each new bill in that same transaction (the outbox), so a
// bill and its event commit or roll back together: a bill is never made unannounced, and a rolled-back
// run announces nothing. The lock serialises runs of the account (also of different periods), the unique key on
// (account, period, currency) and the unique charge id of a bill line are what the database
// enforces if it were ever bypassed: a run never bills twice and a charge is on exactly one bill.
func (s *Service) RunBill(ctx context.Context, accountID, rawPeriod string) (domain.BillRunResult, error) {
	if !domain.ValidAccountID(accountID) {
		return domain.BillRunResult{}, domain.ErrInvalidRequest
	}
	now := s.now()
	period, err := domain.ParsePeriod(rawPeriod, now)
	if err != nil {
		return domain.BillRunResult{}, err
	}
	charges, err := s.src.Charges(ctx, accountID)
	if err != nil {
		return domain.BillRunResult{}, err
	}
	payments, err := s.pay.Payments(ctx, accountID)
	if err != nil {
		return domain.BillRunResult{}, err
	}
	s.backfillOrders(ctx, accountID, charges)
	var result domain.BillRunResult
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		if err := s.repo.LockAccount(ctx, accountID); err != nil {
			return err
		}
		if _, err := s.allocateLater(ctx, accountID, payments, now); err != nil {
			return err
		}
		existing, err := s.repo.BillsOfPeriod(ctx, accountID, period.Label)
		if err != nil {
			return err
		}
		ids := make([]string, len(charges))
		for i, c := range charges {
			ids[i] = c.ID
		}
		billed, err := s.repo.BilledCharges(ctx, ids)
		if err != nil {
			return err
		}
		ended, err := s.repo.Terminations(ctx, accountID)
		if err != nil {
			return err
		}
		checkout, err := s.checkoutPayments(ctx, charges, payments)
		if err != nil {
			return err
		}
		bills, held := domain.Select(accountID, period, charges, billed, ended, checkout, now, uuid.NewString)
		if err := s.settleCredits(ctx, accountID, charges, ended, now); err != nil {
			return err
		}
		credits, err := s.repo.UnappliedCredits(ctx, accountID, period.End)
		if err != nil {
			return err
		}
		bills = domain.ApplyCredits(bills, credits, accountID, period, now, uuid.NewString)
		balances, err := s.repo.OpenCreditBalances(ctx, accountID, period.Start)
		if err != nil {
			return err
		}
		bills = domain.RefreshStates(domain.ApplyBalances(bills, balances))
		result = domain.BillRunResult{Period: period.Label, State: domain.RunNothingToBill, Held: held}
		switch {
		case len(existing) > 0:
			result.State, result.Bills = domain.RunAlreadyBilled, existing
			return nil
		case len(bills) == 0:
			return nil
		}
		for i := range bills {
			c := domain.NewCollection(bills[i])
			bills[i].Collection = &c
		}
		result.State, result.Bills = domain.RunCreated, bills
		if err := s.repo.CreateBills(ctx, bills); err != nil {
			return err
		}
		for _, b := range bills {
			if err := s.pub.PublishBillIssued(ctx, b); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		return domain.BillRunResult{}, err
	}
	result.WrittenOff = domain.WriteOffs(result.Bills)
	if result.State == domain.RunCreated {
		for _, w := range result.WrittenOff {
			slog.WarnContext(ctx, "cents written off as checkout rounding", "billingAccountId", accountID, "billId", w.BillID,
				"paymentId", w.PaymentID, "orderId", w.OrderID, "amountMinor", w.Amount, "currency", w.Currency)
		}
	}
	for _, h := range result.Held {
		slog.WarnContext(ctx, "charge held back from the bill run", "billingAccountId", accountID, "chargeId", h.ChargeID, "reason", h.Reason)
	}
	slog.InfoContext(ctx, "bill run", "billingAccountId", accountID, "period", period.Label, "state", result.State,
		"bills", len(result.Bills), "held", len(result.Held))
	return result, nil
}

// maxBackfill bounds how many orders one bill run looks up in Order Management: the lookups run
// before the run's transaction, one request each, and the rest are looked up by the next run.
const maxBackfill = 20

// backfillOrders records the checkout saga of the orders of the unbilled recurring charges that have
// none, read from Order Management, so an order completed before Billing recorded the link from
// evt.order.management.completed (gap-025-invoicing-payment-allocation) is not held back
// (orderNotRecorded) for ever. It runs before the run's transaction, so no request to another
// service is made under the account's lock, and it never fails the run: a lookup that fails or
// finds no completed order leaves the order held back, as it was, and is tried again by the next
// run. Recording is the event's own (RecordOrder: the first saga of an order stands), so a race
// with the event, or with a second run, changes nothing twice. An order that names another customer
// than the account is never recorded (the account is the customer: a charge on this account naming
// another customer's order would otherwise be paid by that customer's payment).
func (s *Service) backfillOrders(ctx context.Context, accountID string, charges []domain.RatedCharge) {
	if s.orders == nil {
		return
	}
	var orders []string
	seen := map[string]bool{}
	for _, c := range charges {
		if c.Type == domain.TypeRecurring && !c.IsBilled && c.OrderID != "" && !seen[c.OrderID] {
			seen[c.OrderID] = true
			orders = append(orders, c.OrderID)
		}
	}
	if len(orders) == 0 {
		// nothing left to look up: the account's cursor is no longer needed
		s.backfillBatch(accountID, nil)
		return
	}
	known, err := s.repo.OrderSagas(ctx, orders)
	if err != nil {
		slog.WarnContext(ctx, "order sagas not read: orders are not backfilled", "billingAccountId", accountID, "error", err)
		return
	}
	var pending []string
	for _, id := range orders {
		if _, ok := known[id]; !ok {
			pending = append(pending, id)
		}
	}
	for _, id := range s.backfillBatch(accountID, pending) {
		s.backfillOrder(ctx, accountID, id)
	}
}

// backfillBatch picks the orders this run looks up: all of them up to maxBackfill, else maxBackfill
// of them, in order id order, starting after the last order id the previous run looked up (and
// wrapping), so that orders that never resolve (unknown, not completed, another customer's) do not
// take every run's lookups and starve the orders after them. The cursor is an order id, not an index,
// so orders recorded (or added) between runs do not make a run skip any: every pending order is
// reached within ceil(n/maxBackfill) runs. It is remembered per account in memory (per replica); a
// restart begins at the first.
func (s *Service) backfillBatch(accountID string, pending []string) []string {
	s.backfillMu.Lock()
	defer s.backfillMu.Unlock()
	if len(pending) <= maxBackfill {
		delete(s.backfillAt, accountID)
		return pending
	}
	slog.Info("more orders to backfill than one run looks up: the rest wait for the next runs", "billingAccountId", accountID, "orders", len(pending))
	if s.backfillAt == nil {
		s.backfillAt = map[string]string{}
	}
	sorted := append([]string(nil), pending...)
	sort.Strings(sorted)
	start := sort.SearchStrings(sorted, s.backfillAt[accountID]+"\x00") % len(sorted)
	batch := make([]string, 0, maxBackfill)
	for i := 0; i < maxBackfill; i++ {
		batch = append(batch, sorted[(start+i)%len(sorted)])
	}
	s.backfillAt[accountID] = batch[len(batch)-1]
	return batch
}

// backfillOrder looks one order up and records its saga; see backfillOrders.
func (s *Service) backfillOrder(ctx context.Context, accountID, orderID string) {
	evt, found, err := s.orders.CompletedOrder(ctx, orderID)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "order not read from order management: it stays held back", "billingAccountId", accountID, "orderId", orderID, "error", err)
		return
	case !found:
		slog.InfoContext(ctx, "order is unknown or not completed in order management: it stays held back", "billingAccountId", accountID, "orderId", orderID)
		return
	case evt.Validate() != nil || evt.OrderID != orderID || evt.CustomerID != accountID:
		slog.WarnContext(ctx, "order of order management is not a completed order of this account: it is not recorded", "billingAccountId", accountID, "orderId", orderID)
		return
	}
	if err := s.OrderCompleted(ctx, evt); err != nil {
		slog.WarnContext(ctx, "order saga not recorded: it stays held back", "billingAccountId", accountID, "orderId", orderID, "error", err)
		return
	}
	slog.InfoContext(ctx, "order saga backfilled from order management", "billingAccountId", accountID, "orderId", orderID, "sagaId", evt.SagaID)
}

// checkoutPayments is what the run knows of how the orders of the charges were paid at checkout:
// the saga of each order (recorded from evt.order.management.completed), the account's payments and
// what earlier bills already took of each. Called under the account's lock, so no other run takes
// from a payment while this one decides.
func (s *Service) checkoutPayments(ctx context.Context, charges []domain.RatedCharge, payments []domain.Payment) (*domain.CheckoutPayments, error) {
	var orders, paymentIDs []string
	seen := map[string]bool{}
	for _, c := range charges {
		if c.OrderID != "" && !seen[c.OrderID] {
			seen[c.OrderID] = true
			orders = append(orders, c.OrderID)
		}
	}
	for _, p := range payments {
		paymentIDs = append(paymentIDs, p.ID)
	}
	sagas, err := s.repo.OrderSagas(ctx, orders)
	if err != nil {
		return nil, err
	}
	allocations, err := s.repo.AllocatedPayments(ctx, paymentIDs)
	if err != nil {
		return nil, err
	}
	taken := map[string]int64{}
	for _, a := range allocations {
		taken[a.PaymentID] += a.Consumed()
	}
	return domain.NewCheckoutPayments(sagas, payments, taken), nil
}

// allocateLater allocates the later payments (captured, naming a bill) not allocated yet, each to
// the bill it names, under the account's lock in the caller's transaction. A payment whose bill is
// not the account's (or does not exist, or has another currency) is skipped and logged: it is never
// forced onto a bill. A payment is allocated once, so a second call allocates nothing again.
func (s *Service) allocateLater(ctx context.Context, accountID string, payments []domain.Payment, now time.Time) (domain.AllocationResult, error) {
	var res domain.AllocationResult
	var later, undone []domain.Payment
	var ids []string
	for _, p := range payments {
		switch {
		case p.IsLater():
			later = append(later, p)
			ids = append(ids, p.ID)
		case p.IsReversed():
			undone = append(undone, p)
		}
	}
	// A payment Account Payment voided or refunded after Billing allocated it is taken off its bill
	// again (once per payment id: the repository answers false for a reversed or never allocated one).
	for _, p := range undone {
		a, reversed, err := s.repo.ReverseAllocation(ctx, accountID, p.ID, p.Status, now)
		if err != nil {
			return res, err
		}
		if reversed {
			a.Currency = p.Currency
			res.Reversed = append(res.Reversed, a)
			slog.WarnContext(ctx, "payment reversed: its allocation was taken off the bill", "billingAccountId", accountID,
				"paymentId", p.ID, "billId", a.BillID, "status", p.Status, "amountMinor", a.Amount, "currency", p.Currency)
		}
	}
	if len(later) == 0 {
		return res, nil
	}
	existing, err := s.repo.AllocatedPayments(ctx, ids)
	if err != nil {
		return res, err
	}
	done := map[string]bool{}
	for _, a := range existing {
		done[a.PaymentID] = a.Kind == domain.AllocBill || done[a.PaymentID]
	}
	for _, p := range later {
		if done[p.ID] {
			continue
		}
		b, err := s.repo.GetBill(ctx, p.BillID)
		if err != nil && !errors.Is(err, domain.ErrNotFound) {
			return res, err
		}
		a, why := domain.LaterAllocation(accountID, p, b, err == nil, now)
		if why != "" {
			slog.WarnContext(ctx, "payment names a bill it cannot be allocated to", "billingAccountId", accountID, "paymentId", p.ID, "billId", p.BillID, "reason", why)
			res.Skipped = append(res.Skipped, domain.Skipped{PaymentID: p.ID, Reason: why})
			continue
		}
		placed, applied, err := s.repo.AllocateToBill(ctx, a)
		if err != nil {
			return res, err
		}
		if applied {
			res.Allocated = append(res.Allocated, placed)
		}
	}
	return res, nil
}

// AllocatePayments reads the account's payments from Account Payment and allocates the later ones
// to their bills (allocateLater), under the account's lock.
func (s *Service) AllocatePayments(ctx context.Context, accountID string) (domain.AllocationResult, error) {
	if !domain.ValidAccountID(accountID) {
		return domain.AllocationResult{}, domain.ErrInvalidRequest
	}
	payments, err := s.pay.Payments(ctx, accountID)
	if err != nil {
		return domain.AllocationResult{}, err
	}
	var res domain.AllocationResult
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		// The account lock comes before any bill row lock, as in RunBill: a run holds it and then
		// locks bill rows (carries), so an allocation that took a row lock first and waited for this
		// lock would deadlock with it. Stale reads are not the issue (AllocateToBill re-reads FOR
		// UPDATE); pinned by TestAllocatePayments_TakesTheAccountLockBeforeAnyBillRowLock.
		if err := s.repo.LockAccount(ctx, accountID); err != nil {
			return err
		}
		var err error
		res, err = s.allocateLater(ctx, accountID, payments, s.now())
		return err
	})
	if err != nil {
		return domain.AllocationResult{}, err
	}
	slog.InfoContext(ctx, "payments allocated", "billingAccountId", accountID, "allocated", len(res.Allocated), "skipped", len(res.Skipped), "reversed", len(res.Reversed))
	return res, nil
}

// OrderCompleted records which checkout saga paid for the order of evt.order.management.completed:
// Rating's charges name the order, Account Payment's checkout payment names the saga, and this is
// the only place the two meet. Idempotent per order (the first saga stands).
func (s *Service) OrderCompleted(ctx context.Context, evt domain.OrderCompletedEvent) error {
	if err := evt.Validate(); err != nil {
		return err
	}
	return s.tm.Run(ctx, func(ctx context.Context) error {
		return s.repo.RecordOrder(ctx, evt.CustomerID, evt.OrderID, evt.SagaID)
	})
}

func (s *Service) GetBill(ctx context.Context, id string) (domain.Bill, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Bill{}, domain.ErrNotFound
	}
	return s.repo.GetBill(ctx, id)
}

func (s *Service) ListBills(ctx context.Context, accountID string, offset, limit int) ([]domain.Bill, int64, error) {
	if !domain.ValidAccountID(accountID) {
		return nil, 0, domain.ErrInvalidRequest
	}
	return s.repo.ListBills(ctx, accountID, offset, limit)
}

// ProductsTerminated records the end of the products the termination order names, under the
// account's lock so it takes turns with a bill run: a run that read the charges before the event
// finishes first, one after it holds the terminated product's later charges back. In the same
// transaction it settles the credit of the unused days of each ended item from the charges Rating
// has (read first: Rating being down must not lose the termination, so the credit then waits for
// the next bill run, which settles every unsettled termination).
func (s *Service) ProductsTerminated(ctx context.Context, evt domain.TerminationEvent) error {
	account, ended, err := evt.Terminations()
	if err != nil {
		return err
	}
	charges, chargesErr := s.src.Charges(ctx, account)
	now := s.now()
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		if err := s.repo.LockAccount(ctx, account); err != nil {
			return err
		}
		if err := s.repo.RecordTerminations(ctx, account, ended, evt.OrderID); err != nil {
			return err
		}
		if chargesErr != nil {
			return nil
		}
		all, err := s.repo.Terminations(ctx, account)
		if err != nil {
			return err
		}
		return s.settleCredits(ctx, account, charges, all, now)
	})
	if err != nil {
		return err
	}
	if chargesErr != nil {
		slog.WarnContext(ctx, "rating could not be read: the credit of the ended products is settled by the next bill run",
			"billingAccountId", account, "terminationOrderId", evt.OrderID, "error", chargesErr)
	}
	slog.InfoContext(ctx, "products terminated: their later charges are not billed", "billingAccountId", account,
		"terminationOrderId", evt.OrderID, "items", len(ended))
	return nil
}

// settleCredits credits the ended products not yet settled from the charges (under the account's
// lock, in the caller's transaction): a credit note per credited charge, and the termination marked
// settled, so a redelivery or a second bill run credits nothing twice. A termination with no
// recurring charge of its item in Rating yet stays unsettled.
func (s *Service) settleCredits(ctx context.Context, accountID string, charges []domain.RatedCharge, ended []domain.Termination, now time.Time) error {
	notes, settled := domain.SettleCredits(accountID, charges, ended, now, uuid.NewString)
	if len(settled) == 0 {
		return nil
	}
	if err := s.repo.SaveCredits(ctx, accountID, notes, settled, now); err != nil {
		return err
	}
	slog.InfoContext(ctx, "credit of the unused days settled", "billingAccountId", accountID, "terminations", len(settled), "creditNotes", len(notes))
	return nil
}

func (s *Service) GetCreditNote(ctx context.Context, id string) (domain.CreditNote, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.CreditNote{}, domain.ErrNotFound
	}
	return s.repo.GetCreditNote(ctx, id)
}

func (s *Service) ListCreditNotes(ctx context.Context, accountID string, offset, limit int) ([]domain.CreditNote, int64, error) {
	if !domain.ValidAccountID(accountID) {
		return nil, 0, domain.ErrInvalidRequest
	}
	return s.repo.ListCreditNotes(ctx, accountID, offset, limit)
}
