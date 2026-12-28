// Package usecase implements the Billing and Invoicing use cases.
package usecase

import (
	"context"
	"log/slog"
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
	pub  ports.EventPublisher
	now  func() time.Time
}

// New returns the service over its repository, transaction manager, charge source and event
// publisher.
func New(repo ports.Repository, tm ports.TransactionManager, src ports.ChargeSource, pub ports.EventPublisher) *Service {
	return &Service{repo: repo, tm: tm, src: src, pub: pub, now: time.Now}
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
	var result domain.BillRunResult
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		if err := s.repo.LockAccount(ctx, accountID); err != nil {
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
		bills, held := domain.Select(accountID, period, charges, billed, ended, now, uuid.NewString)
		result = domain.BillRunResult{Period: period.Label, State: domain.RunNothingToBill, Held: held}
		switch {
		case len(existing) > 0:
			result.State, result.Bills = domain.RunAlreadyBilled, existing
			return nil
		case len(bills) == 0:
			return nil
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
	for _, h := range result.Held {
		slog.WarnContext(ctx, "charge held back from the bill run", "billingAccountId", accountID, "chargeId", h.ChargeID, "reason", h.Reason)
	}
	slog.InfoContext(ctx, "bill run", "billingAccountId", accountID, "period", period.Label, "state", result.State,
		"bills", len(result.Bills), "held", len(result.Held))
	return result, nil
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
// finishes first, one after it holds the terminated product's later charges back.
func (s *Service) ProductsTerminated(ctx context.Context, evt domain.TerminationEvent) error {
	account, ended, err := evt.Terminations()
	if err != nil {
		return err
	}
	err = s.tm.Run(ctx, func(ctx context.Context) error {
		if err := s.repo.LockAccount(ctx, account); err != nil {
			return err
		}
		return s.repo.RecordTerminations(ctx, account, ended, evt.OrderID)
	})
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "products terminated: their later charges are not billed", "billingAccountId", account,
		"terminationOrderId", evt.OrderID, "items", len(ended))
	return nil
}
