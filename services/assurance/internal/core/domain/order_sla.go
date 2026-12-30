package domain

import (
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Routing keys of the order level SLA clock (gap-025-assurance-b2b-order-sla). The four events
// are consumed from q.assurance.order.sla (bound to ex.domain.order, scripts/rabbitmq/definitions.json);
// the breach is published to ex.domain.assurance.
const (
	// EvtOrderManagementCreated places the order: the clock of a B2B order starts with it.
	EvtOrderManagementCreated = "evt.order.management.created"
	// EvtOrderManagementReviewed is the answer to the credit review of a held order: an approval
	// releases the order, which is never announced as created, so the clock of a B2B order starts
	// with it (gap-025-assurance-b2b-order-sla-followups).
	EvtOrderManagementReviewed = "evt.order.management.reviewed"
	// EvtOrderFulfilmentChanged carries the service order state of the order: completed ends the clock.
	EvtOrderFulfilmentChanged = "evt.order.management.fulfilment.changed"
	// EvtOrderManagementCancelled ends the clock of a cancelled order.
	EvtOrderManagementCancelled = "evt.order.management.cancelled"
	// EvtOrderSLABreached is published once for an order still unfulfilled when its due date passed.
	EvtOrderSLABreached = "evt.order.sla.breached"

	// ReviewApproved is the reviewed decision that releases a held order; ReviewApplied and
	// ReviewAlreadyApplied are the results that mean the order is released (a conflict is not).
	ReviewApproved       = "approved"
	ReviewApplied        = "applied"
	ReviewAlreadyApplied = "already_applied"

	// FulfilmentCompleted and FulfilmentCancelled are the fulfilmentState values that end the clock.
	FulfilmentCompleted = "completed"
	FulfilmentCancelled = "cancelled"
	// CancelResultCancelled and CancelResultAlreadyCancelled are the results of
	// evt.order.management.cancelled that mean the order is cancelled.
	CancelResultCancelled        = "cancelled"
	CancelResultAlreadyCancelled = "already_cancelled"
)

// Order clock statuses: open while the order waits for its fulfilment, then fulfilled or cancelled.
// Only an open clock can breach; every status but open and pending is final.
//
// pending is an order whose customer could not be asked yet (Customer Management did not answer):
// the row keeps the order, the time it was placed and the retry state, and the monitor asks again
// with a growing delay, so an outage never loses an order. A pending row ends as open (B2B),
// not_b2b (B2C) or unclassified (the customer is unknown or has no party type: never guessed).
//
// A fulfilled or cancelled row with no customer is a tombstone: the order ended before its
// created event was processed (out-of-order delivery), and the row, unique per order, stops the
// created event from starting a clock for an order that is already over.
const (
	OrderSLAOpen         = "open"
	OrderSLAPending      = "pending"
	OrderSLAFulfilled    = "fulfilled"
	OrderSLACancelled    = "cancelled"
	OrderSLANotB2B       = "not_b2b"
	OrderSLAUnclassified = "unclassified"
)

// Lookup retry delays of a pending order: OrderLookupRetryBase doubling per attempt up to
// OrderLookupRetryMax.
const (
	OrderLookupRetryBase = 15 * time.Second
	OrderLookupRetryMax  = 10 * time.Minute
)

// OrderLookupClaimLease is how long a replica that took a pending order for a lookup (claimed it)
// keeps it to itself: the other replicas do not list it until the lease ends. It is longer than
// the Customer Management query's timeout, so a lookup normally ends inside it; a replica that dies
// mid-lookup leaves the order to the next tick after the lease.
const OrderLookupClaimLease = time.Minute

// OrderLookupDelay is the wait before the retry that follows the given number of failed attempts.
func OrderLookupDelay(attempts int) time.Duration {
	if attempts < 0 {
		attempts = 0
	}
	if attempts >= 16 || OrderLookupRetryBase<<attempts > OrderLookupRetryMax {
		return OrderLookupRetryMax
	}
	return OrderLookupRetryBase << attempts
}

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
	// Attempts and NextAttemptAt are the lookup retry state of a pending order.
	Attempts      int
	NextAttemptAt *time.Time
	// Tombstone marks a row written by NewOrderTombstone and nothing else, so a tombstone is never
	// mistaken for a pending row closed in the same instant it was placed.
	Tombstone bool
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

// NewPendingOrderSLA records a placed order whose customer could not be asked yet: placed now,
// asked again after OrderLookupDelay(0). The due date is set when the clock opens.
func NewPendingOrderSLA(o PlacedOrder, now time.Time) OrderSLA {
	next := now.Add(OrderLookupDelay(0))
	return OrderSLA{
		ID: uuid.NewString(), OrderID: o.OrderID, SagaID: o.SagaID, CustomerID: o.CustomerID,
		Status: OrderSLAPending, PlacedAt: now, DueAt: now, CreatedAt: now, UpdatedAt: now, NextAttemptAt: &next,
	}
}

// NewOrderTombstone records that the order ended (fulfilled or cancelled) before it was seen
// placed: a closed row without a customer that no clock can replace (the order id is unique).
func NewOrderTombstone(orderID, status string, now time.Time) OrderSLA {
	return OrderSLA{
		ID: uuid.NewString(), OrderID: orderID, Status: status,
		PlacedAt: now, DueAt: now, ClosedAt: &now, CreatedAt: now, UpdatedAt: now, Tombstone: true,
	}
}

// Activate opens the clock of a pending order that Customer Management classified as B2B: due
// after the rule's duration counted from when the order was placed (not from this retry). It
// reports whether it did; only a pending order opens.
func (s *OrderSLA) Activate(rules OrderSLARules, now time.Time) (bool, error) {
	if s.Status != OrderSLAPending {
		return false, nil
	}
	d, ok := rules.Duration(s.CustomerID)
	if !ok {
		return false, fmt.Errorf("no order SLA rule for customer %q and no %s rule", s.CustomerID, AnyCustomer)
	}
	s.Status, s.DueAt, s.NextAttemptAt, s.UpdatedAt = OrderSLAOpen, s.PlacedAt.Add(d), nil, now
	return true, nil
}

// Defer records a failed lookup of a pending order and schedules the next one.
func (s *OrderSLA) Defer(now time.Time) {
	s.Attempts++
	next := now.Add(OrderLookupDelay(s.Attempts))
	s.NextAttemptAt, s.UpdatedAt = &next, now
}

// Resolve ends a pending order without a clock: not_b2b or unclassified. It reports whether it
// did; only a pending order resolves. The row keeps no customer id: nothing needs it any more
// and it may be a private individual's.
func (s *OrderSLA) Resolve(status string, now time.Time) bool {
	if s.Status != OrderSLAPending {
		return false
	}
	s.Status, s.ClosedAt, s.NextAttemptAt, s.UpdatedAt, s.CustomerID = status, &now, nil, now, ""
	return true
}

// Close ends an open (or still pending) clock as fulfilled or cancelled and reports whether it
// changed: a clock that is already final stays as it is (a repeated or contradicting event
// changes nothing). A pending row drops its customer id (it never became a clock); an open B2B
// clock keeps it.
func (s *OrderSLA) Close(status string, now time.Time) bool {
	if s.Status != OrderSLAOpen && s.Status != OrderSLAPending {
		return false
	}
	if s.Status == OrderSLAPending {
		s.CustomerID = ""
	}
	s.Status, s.ClosedAt, s.NextAttemptAt, s.UpdatedAt = status, &now, nil, now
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
