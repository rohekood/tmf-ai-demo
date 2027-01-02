// Package usecase implements the Rating use cases.
package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"

	"tmf/services/rating/internal/core/domain"
	"tmf/services/rating/internal/core/ports"
)

// Service implements ports.Rating.
type Service struct {
	repo ports.Repository
	tm   ports.TransactionManager
	pub  ports.EventPublisher
	// pricer prices usage; nil when the service has no Pricing configured (usage is then refused).
	pricer ports.UsagePricer
	// accounts resolves a customer's TMF666 billing account; nil when Account Payment is not
	// configured (charges then name the customer id, as before).
	accounts ports.AccountResolver
	// orders reads the stored order a hand rating names; nil when Order Management is not
	// configured (rating by hand is then refused with domain.ErrOrdersDisabled).
	orders ports.OrderSource
	now    func() time.Time
}

// Option configures New.
type Option func(*Service)

// WithAccounts makes charges name the customer's TMF666 billing account (its id and href) on the
// read API and in evt.billing.charge.created.
func WithAccounts(a ports.AccountResolver) Option { return func(s *Service) { s.accounts = a } }

// WithOrders lets an operator rate a completed order by hand: its customer, items and prices are
// read from the order stored in Order Management, never taken from the request.
func WithOrders(o ports.OrderSource) Option { return func(s *Service) { s.orders = o } }

// New returns the service over its repository, transaction manager and event publisher. pricer
// prices usage and may be nil: usage rating is then refused with domain.ErrUsageDisabled.
func New(repo ports.Repository, tm ports.TransactionManager, pricer ports.UsagePricer, pub ports.EventPublisher, opts ...Option) *Service {
	s := &Service{repo: repo, tm: tm, pricer: pricer, pub: pub, now: time.Now}
	for _, o := range opts {
		o(s)
	}
	return s
}

// accountFor returns the customer's billing account id, or "" when no lookup is configured. A
// customer without an account is domain.ErrNoAccount. The account is looked up before a write's
// transaction opens, so no transaction waits on Account Payment.
func (s *Service) accountFor(ctx context.Context, customerID string) (string, error) {
	if s.accounts == nil {
		return "", nil
	}
	return s.accounts.AccountOf(ctx, customerID)
}

// readAccount is accountFor for a stored charge: a customer without an account (a charge stored
// before accounts were resolved) keeps the customer id as its account reference instead of
// failing the read.
func (s *Service) readAccount(ctx context.Context, customerID string) (string, error) {
	id, err := s.accountFor(ctx, customerID)
	if errors.Is(err, domain.ErrNoAccount) {
		return "", nil
	}
	return id, err
}

var _ ports.Rating = (*Service)(nil)

// RateOrder rates the completed order and stores its charges in one transaction. Storing is
// idempotent per (order, item, type) by a database unique key, so a redelivery, a duplicate event
// or a second replica inserts nothing more; a retry after a failure completes the rest. Each
// charge it inserts is announced (evt.billing.charge.created) in the same transaction through the
// outbox, a skipped one is not, so an announcement is never lost nor repeated by a redelivery.
func (s *Service) RateOrder(ctx context.Context, e domain.OrderEvent) error {
	if err := e.Validate(); err != nil {
		return err
	}
	if e.CustomerID == "" {
		slog.WarnContext(ctx, "order completed event without a customerId: nothing rated", "orderId", e.OrderID)
		return nil
	}
	_, err := s.rateOrder(ctx, e)
	return err
}

// RateOrderWithTaxRates rates the completed order orderId, whose recurring entries carry no VAT
// rate, with the rates the operator named (domain.WithTaxRates). The order itself (customer, items,
// quantities, prices) is the one stored in Order Management (TMF622 productOrder/{id}): the caller
// supplies nothing but its id and the rates. An order that is not completed or has charges already
// is refused. It stores and announces as RateOrder does, so it is idempotent too: an order the
// consumer rates meanwhile is not charged twice.
func (s *Service) RateOrderWithTaxRates(ctx context.Context, orderID string, rates map[string]json.Number) ([]domain.Charge, error) {
	if s.orders == nil {
		return nil, domain.ErrOrdersDisabled
	}
	if _, err := uuid.Parse(orderID); err != nil {
		return nil, fmt.Errorf("%w: orderId is not a UUID", domain.ErrInvalidRating)
	}
	rated, err := s.repo.OrderRated(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if rated {
		return nil, domain.ErrOrderRated
	}
	e, err := s.orders.CompletedOrder(ctx, orderID)
	if err != nil {
		return nil, err
	}
	if e.CustomerID == "" {
		return nil, fmt.Errorf("%w: the order has no customer", domain.ErrInvalidRating)
	}
	items, err := domain.WithTaxRates(e.Items, rates)
	if err != nil {
		return nil, err
	}
	e.Items = items
	inserted, err := s.rateOrder(ctx, e)
	if err == nil {
		slog.InfoContext(ctx, "order rated by hand with operator tax rates", "orderId", e.OrderID, "created", len(inserted))
	}
	return inserted, err
}

// rateOrder rates the order (one with a customer) and returns the charges it inserted.
func (s *Service) rateOrder(ctx context.Context, e domain.OrderEvent) ([]domain.Charge, error) {
	charges, err := domain.Rate(e, s.now())
	if err != nil {
		return nil, err
	}
	if len(charges) == 0 {
		slog.InfoContext(ctx, "order has nothing to charge", "orderId", e.OrderID)
		return nil, nil
	}
	accountID, err := s.accountFor(ctx, e.CustomerID)
	if err != nil {
		return nil, err
	}
	var inserted []domain.Charge
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		if inserted, err = s.repo.CreateCharges(ctx, charges); err != nil {
			return err
		}
		// A copy: the repository's slice is not ours to change.
		inserted = slices.Clone(inserted)
		for i := range inserted {
			inserted[i].AccountID = accountID
			if err := s.pub.PublishChargeCreated(ctx, inserted[i]); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "order rated", "orderId", e.OrderID, "customerId", e.CustomerID,
		"charges", len(charges), "created", len(inserted))
	return inserted, nil
}

// ReverseOrder reverses the charges of an order that was cancelled (TMF622 cancelProductOrder,
// evt.order.management.cancelled): a reversal record per charge, never a delete, and one
// evt.billing.charge.reversed per charge reversed, in the same transaction. It is idempotent per
// charge by the reversal's primary key, so a redelivery, a duplicate or a second replica reverses
// nothing more; an order with no charges (never rated, or a usage-only customer) and a not_found
// result are no-ops. Usage charges belong to no order and are never reversed.
func (s *Service) ReverseOrder(ctx context.Context, e domain.OrderCancelled) error {
	if err := e.Validate(); err != nil {
		return err
	}
	if !e.Reverses() {
		slog.InfoContext(ctx, "order cancel without a cancelled order: nothing reversed", "orderId", e.OrderID, "result", e.Result)
		return nil
	}
	existing, err := s.repo.OrderCharges(ctx, e.OrderID)
	if err != nil {
		return err
	}
	if len(existing) == 0 {
		slog.InfoContext(ctx, "cancelled order has no charges: nothing reversed", "orderId", e.OrderID)
		return nil
	}
	// A customer without an account still has its charges reversed (the account only names them).
	accountID, err := s.readAccount(ctx, existing[0].CustomerID)
	if err != nil {
		return err
	}
	var reversed []domain.Charge
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		if reversed, err = s.repo.ReverseOrderCharges(ctx, e.OrderID, s.now()); err != nil {
			return err
		}
		for _, c := range reversed {
			c.AccountID = accountID
			if err := s.pub.PublishChargeReversed(ctx, c); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	slog.InfoContext(ctx, "order charges reversed", "orderId", e.OrderID, "customerId", existing[0].CustomerID,
		"charges", len(existing), "reversed", len(reversed))
	return nil
}

func (s *Service) GetCharge(ctx context.Context, id string) (domain.Charge, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Charge{}, domain.ErrNotFound
	}
	c, err := s.repo.GetCharge(ctx, id)
	if err != nil {
		return domain.Charge{}, err
	}
	if c.AccountID, err = s.readAccount(ctx, c.CustomerID); err != nil {
		return domain.Charge{}, err
	}
	return c, nil
}

func (s *Service) ListCharges(ctx context.Context, customerID string, offset, limit int) ([]domain.Charge, int64, error) {
	if !domain.ValidCustomerID(customerID) {
		return nil, 0, domain.ErrInvalidRequest
	}
	items, total, err := s.repo.ListCharges(ctx, customerID, offset, limit)
	if err != nil || len(items) == 0 {
		return items, total, err
	}
	accountID, err := s.readAccount(ctx, customerID)
	if err != nil {
		return nil, 0, err
	}
	for i := range items {
		items[i].AccountID = accountID
	}
	return items, total, nil
}

// RateUsage rates a usage record into a usage charge. Pricing prices it (the whole quantity: net,
// tax rate and tax); Rating stores the answer. Storing is idempotent per usage id by a database
// unique key: a record that is rated already answers its stored charge without asking Pricing
// again (the first price stays), and a second replica racing on the same id inserts nothing. The
// same id with other content is domain.ErrUsageConflict. A usage priced at zero is stored as a zero charge, so a redelivery and a reused id are
// recognised as for any other usage.
// Nothing is stored when Pricing fails, so the source can resend.
func (s *Service) RateUsage(ctx context.Context, u domain.UsageRecord) (ports.UsageResult, error) {
	if s.pricer == nil {
		return ports.UsageResult{}, domain.ErrUsageDisabled
	}
	if err := u.Validate(); err != nil {
		return ports.UsageResult{}, err
	}
	if c, err := s.repo.GetUsageCharge(ctx, u.ID); err == nil {
		return s.rated(ctx, u, c)
	} else if !errors.Is(err, domain.ErrNotFound) {
		return ports.UsageResult{}, err
	}
	answer, err := s.pricer.PriceUsage(ctx, domain.UsagePriceQuery{
		CustomerID: u.CustomerID, OfferingID: u.OfferingID, UsageType: u.Type, Quantity: u.Quantity, Date: u.Date,
	})
	if err != nil {
		return ports.UsageResult{}, err
	}
	c, err := domain.RateUsage(u, answer, s.now())
	if err != nil {
		return ports.UsageResult{}, err
	}
	// Free usage is never announced, so it needs no account.
	if !c.Free() {
		if c.AccountID, err = s.accountFor(ctx, u.CustomerID); err != nil {
			return ports.UsageResult{}, err
		}
	}
	var inserted bool
	if err := s.tm.Run(ctx, func(ctx context.Context) (err error) {
		if inserted, err = s.repo.CreateUsageCharge(ctx, c); err != nil || !inserted || c.Free() {
			return err
		}
		// Free usage is stored but never announced: there is nothing to bill, and the read API
		// hides it too.
		return s.pub.PublishChargeCreated(ctx, c)
	}); err != nil {
		return ports.UsageResult{}, err
	}
	if inserted {
		slog.InfoContext(ctx, "usage rated", "usageId", u.ID, "customerId", u.CustomerID, "usageType", u.Type, "free", c.Free())
		return ports.UsageResult{Charge: c, Created: true, Free: c.Free()}, nil
	}
	// Another delivery stored it between the lookup and the insert.
	stored, err := s.repo.GetUsageCharge(ctx, u.ID)
	if err != nil {
		return ports.UsageResult{}, err
	}
	return s.rated(ctx, u, stored)
}

// rated answers the stored charge of a record that was rated before, or the conflict.
func (s *Service) rated(ctx context.Context, u domain.UsageRecord, stored domain.Charge) (ports.UsageResult, error) {
	if !u.Same(stored) {
		return ports.UsageResult{}, domain.ErrUsageConflict
	}
	var err error
	if stored.AccountID, err = s.readAccount(ctx, stored.CustomerID); err != nil {
		return ports.UsageResult{}, err
	}
	return ports.UsageResult{Charge: stored, Free: stored.Free()}, nil
}
