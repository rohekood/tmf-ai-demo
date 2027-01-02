// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"encoding/json"

	"tmf/services/rating/internal/core/domain"
)

// Repository stores the charge records. Every write takes the context's transaction
// (TransactionManager.Run), so the audit trigger records who changed what.
type Repository interface {
	// CreateCharges inserts the charges that are not stored yet and returns the ones it inserted.
	// A charge is stored when its (order, item, type) already has a record: it is skipped, never
	// replaced and not returned, so a redelivered order changes nothing. The charges of an erased
	// customer are legal records (D3): they are stored under a tombstone id and not returned, so
	// nothing is announced for an account that no longer exists.
	CreateCharges(ctx context.Context, charges []domain.Charge) (inserted []domain.Charge, err error)
	GetCharge(ctx context.Context, id string) (domain.Charge, error)
	// ListCharges returns the customer's charges, newest first, and their total.
	ListCharges(ctx context.Context, customerID string, offset, limit int) ([]domain.Charge, int64, error)
	// OrderRated reports whether the order has any charge stored.
	OrderRated(ctx context.Context, orderID string) (bool, error)
	// CreateUsageCharge inserts the usage charge unless its usage id is stored already and reports
	// whether it inserted it. A stored record is never replaced. It is domain.ErrCustomerErased for an
	// erased customer: usage that was not rated before the erase is not a legal record and is dropped.
	CreateUsageCharge(ctx context.Context, c domain.Charge) (inserted bool, err error)
	// GetUsageCharge returns the charge of the usage record, or domain.ErrNotFound.
	GetUsageCharge(ctx context.Context, usageID string) (domain.Charge, error)
	// CustomerErased reports whether the customer was erased (the tombstone ledger,
	// docs/architecture/PERSONAL_DATA.md s.4.5). CreateCharges and CreateUsageCharge check it again
	// inside the transaction, serialised with the erase.
	CustomerErased(ctx context.Context, customerID string) (bool, error)
}

// CustomerEraser erases one customer's personal data in one local transaction
// (docs/architecture/PERSONAL_DATA.md s.4.3 and 4.6): it is idempotent, and it returns an error
// only for a failure that a retry can fix.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) error
}

// UsagePricer prices usage: Pricing owns prices, tax and discounts, so Rating asks it and keeps no
// price logic of its own. It returns domain.ErrNoUsagePrice when the offering has no price for the
// usage type and an error wrapping domain.ErrPriceUnavailable when it cannot answer.
type UsagePricer interface {
	PriceUsage(ctx context.Context, q domain.UsagePriceQuery) (domain.UsagePriceAnswer, error)
}

// AccountResolver finds the TMF666 billing account of a customer: Account Payment owns the
// accounts and their ids. It returns domain.ErrNoAccount when the customer has none and an error
// wrapping domain.ErrAccountUnavailable when it cannot answer.
type AccountResolver interface {
	AccountOf(ctx context.Context, customerID string) (accountID string, err error)
}

// OrderSource reads a stored order from Order Management (TMF622 GET productOrder/{id}): the only
// trusted source of an order's customer, items and prices for rating it by hand. It returns
// domain.ErrNotFound for an unknown order, domain.ErrOrderNotCompleted for one that is not in state
// completed and an error wrapping domain.ErrOrdersUnavailable when it cannot answer.
type OrderSource interface {
	CompletedOrder(ctx context.Context, orderID string) (domain.OrderEvent, error)
}

// UsageResult is the outcome of rating a usage record.
type UsageResult struct {
	// Charge is the record's charge (a zero charge when Free).
	Charge domain.Charge
	// Created is false for a record that was rated before (a redelivery).
	Created bool
	// Free is true when Pricing priced the usage at zero: the charge is stored but there is nothing to bill.
	Free bool
}

// EventPublisher records the events of the service. It does not publish: the adapter writes each
// event as an outbox row on the transaction in ctx (so it must run inside TransactionManager.Run)
// and a relay publishes it at-least-once.
type EventPublisher interface {
	// PublishChargeCreated records evt.billing.charge.created for a charge that was just inserted.
	PublishChargeCreated(ctx context.Context, c domain.Charge) error
}

// TransactionManager runs fn in one database transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// Rating is what the event handler and the REST handlers call.
type Rating interface {
	// RateOrder rates a completed order into charge records, once per order item and charge type.
	RateOrder(ctx context.Context, e domain.OrderEvent) error
	// RateOrderWithTaxRates rates the completed order orderId, which carries no VAT rate (its
	// recurring entries lack taxRate), with the rates an operator read off the catalog, keyed by item
	// key (domain.WithTaxRates), and returns the charges it inserted. The customer, items and prices
	// are those of the order stored in Order Management, never the caller's. Refused:
	// domain.ErrOrdersDisabled (no Order Management), domain.ErrNotFound, domain.ErrOrderNotCompleted,
	// domain.ErrOrderRated (it has charges), domain.ErrInvalidRating (rates that do not fit, or no
	// customer). Like RateOrder it is idempotent per (order, item, type).
	RateOrderWithTaxRates(ctx context.Context, orderID string, rates map[string]json.Number) ([]domain.Charge, error)
	GetCharge(ctx context.Context, id string) (domain.Charge, error)
	ListCharges(ctx context.Context, customerID string, offset, limit int) ([]domain.Charge, int64, error)
	// RateUsage rates one usage record into a usage charge, once per usage id.
	RateUsage(ctx context.Context, u domain.UsageRecord) (UsageResult, error)
}
