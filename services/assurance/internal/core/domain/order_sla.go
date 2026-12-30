package domain

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Routing keys of the order level SLA clock (gap-025-assurance-b2b-order-sla). The three events
// are consumed from q.assurance.order.sla (bound to ex.domain.order, scripts/rabbitmq/definitions.json);
// the breach is published to ex.domain.assurance.
const (
	// EvtOrderManagementCreated places the order: the clock of a B2B order starts with it.
	EvtOrderManagementCreated = "evt.order.management.created"
	// EvtOrderFulfilmentChanged carries the service order state of the order: completed ends the clock.
	EvtOrderFulfilmentChanged = "evt.order.management.fulfilment.changed"
	// EvtOrderManagementCancelled ends the clock of a cancelled order.
	EvtOrderManagementCancelled = "evt.order.management.cancelled"
	// EvtOrderSLABreached is published once for an order still unfulfilled when its due date passed.
	EvtOrderSLABreached = "evt.order.sla.breached"

	// FulfilmentCompleted and FulfilmentCancelled are the fulfilmentState values that end the clock.
	FulfilmentCompleted = "completed"
	FulfilmentCancelled = "cancelled"
	// CancelResultCancelled and CancelResultAlreadyCancelled are the results of
	// evt.order.management.cancelled that mean the order is cancelled.
	CancelResultCancelled        = "cancelled"
	CancelResultAlreadyCancelled = "already_cancelled"
)

// Order clock statuses: open while the order waits for its fulfilment, then fulfilled or cancelled.
// Only an open clock can breach; fulfilled and cancelled are final.
const (
	OrderSLAOpen      = "open"
	OrderSLAFulfilled = "fulfilled"
	OrderSLACancelled = "cancelled"
)

// ErrUnclassifiedCustomer is a customer whose party type is neither Individual nor Organization
// (or that Customer Management does not know): whether it is B2B is not guessed, the event can
// never be processed as it is and is dead-lettered for an operator.
var ErrUnclassifiedCustomer = errors.New("customer cannot be classified as B2C or B2B")

// IsB2B classifies a customer from the party type Customer Management records: an Organization is
// a business (B2B), an Individual a consumer (B2C); the same rule Customer Engagement applies. Any
// other value, including none, is ErrUnclassifiedCustomer.
func IsB2B(partyType string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(partyType)) {
	case "organization":
		return true, nil
	case "individual":
		return false, nil
	}
	return false, ErrUnclassifiedCustomer
}

// AnyCustomer in an order rule table is the rule of every customer without a rule of its own.
const AnyCustomer = "*"

// DefaultOrderSLA is the time a B2B order may take, from placed to fulfilled, when no rule names
// its customer. It is a placeholder chosen by the implementation, not an owner figure.
const DefaultOrderSLA = 120 * time.Hour

// OrderSLARules is the rule table of the order level clock: the time a B2B order may take, keyed
// by customer id, with AnyCustomer as the default. Configuration (ParseOrderSLARules).
type OrderSLARules map[string]time.Duration

// DefaultOrderSLARules is one rule for every B2B customer: DefaultOrderSLA.
func DefaultOrderSLARules() OrderSLARules { return OrderSLARules{AnyCustomer: DefaultOrderSLA} }

// Duration is the allowed time of the customer: its own rule, else the default; false when the
// table has neither.
func (r OrderSLARules) Duration(customerID string) (time.Duration, bool) {
	if d, ok := r[customerID]; ok {
		return d, true
	}
	d, ok := r[AnyCustomer]
	return d, ok
}

// ParseOrderSLARules returns the default rules with the overrides of spec applied: comma separated
// "customerId=duration" entries (the id or AnyCustomer, a Go duration such as 96h), for example
// "*=96h,cust-7=48h". An empty spec is the defaults.
func ParseOrderSLARules(spec string) (OrderSLARules, error) {
	rules := DefaultOrderSLARules()
	if strings.TrimSpace(spec) == "" {
		return rules, nil
	}
	for _, entry := range strings.Split(spec, ",") {
		key, value, ok := strings.Cut(strings.TrimSpace(entry), "=")
		if !ok || key == "" || tooLong(key, maxIDLen) {
			return nil, fmt.Errorf("order SLA rule %q is not customerId=duration (the id at most %d characters, or %s)", entry, maxIDLen, AnyCustomer)
		}
		d, err := time.ParseDuration(value)
		if err != nil || d <= 0 {
			return nil, fmt.Errorf("order SLA rule %q: the duration must be a positive Go duration such as 96h", entry)
		}
		rules[key] = d
	}
	return rules, nil
}

// String lists the rules sorted, for the startup log.
func (r OrderSLARules) String() string {
	parts := make([]string, 0, len(r))
	for k, d := range r {
		parts = append(parts, k+"="+d.String())
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// OrderSLA is the clock of one B2B product order (TMF623): placed at PlacedAt, due at DueAt, ended
// by its fulfilment or cancellation (ClosedAt), breached when found open after DueAt (BreachedAt,
// once). CustomerID is an opaque id.
type OrderSLA struct {
	ID         string
	OrderID    string
	SagaID     string
	CustomerID string
	Status     string
	PlacedAt   time.Time
	DueAt      time.Time
	ClosedAt   *time.Time
	BreachedAt *time.Time
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// PlacedOrder is what evt.order.management.created says of an order.
type PlacedOrder struct {
	OrderID    string
	SagaID     string
	CustomerID string
}

// Validate refuses an event that can never be processed: the order id must be a canonical UUID
// (Order Management's), the ids a sane length.
func (o PlacedOrder) Validate() error {
	switch {
	case !IsCanonicalUUID(o.OrderID):
		return invalid("orderId must be a canonical UUID")
	case tooLong(o.SagaID, maxIDLen) || tooLong(o.CustomerID, maxIDLen):
		return invalid("sagaId and customerId are at most %d characters", maxIDLen)
	}
	return nil
}

// NewOrderSLA starts the clock of a placed order: due after the duration the rule table gives its
// customer. A table without a rule for the customer is an error (the default rule normally exists).
func NewOrderSLA(o PlacedOrder, now time.Time, rules OrderSLARules) (OrderSLA, error) {
	d, ok := rules.Duration(o.CustomerID)
	if !ok {
		return OrderSLA{}, fmt.Errorf("no order SLA rule for customer %q and no %s rule", o.CustomerID, AnyCustomer)
	}
	return OrderSLA{
		ID: uuid.NewString(), OrderID: o.OrderID, SagaID: o.SagaID, CustomerID: o.CustomerID,
		Status: OrderSLAOpen, PlacedAt: now, DueAt: now.Add(d), CreatedAt: now, UpdatedAt: now,
	}, nil
}

// Close ends an open clock as fulfilled or cancelled and reports whether it changed: a clock that
// is not open stays as it is (a repeated or contradicting event changes nothing).
func (s *OrderSLA) Close(status string, now time.Time) bool {
	if s.Status != OrderSLAOpen {
		return false
	}
	s.Status, s.ClosedAt, s.UpdatedAt = status, &now, now
	return true
}

// MarkBreached records the breach and reports whether it did: only an open clock whose due date
// passed and that was not marked before can breach, so it breaches exactly once and never after
// its order was fulfilled or cancelled.
func (s *OrderSLA) MarkBreached(now time.Time) bool {
	if s.Status != OrderSLAOpen || s.BreachedAt != nil || !s.DueAt.Before(now) {
		return false
	}
	s.BreachedAt, s.UpdatedAt = &now, now
	return true
}
