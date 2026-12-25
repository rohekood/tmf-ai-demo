// Package domain is the model of Customer Engagement: the notifications (TMF681 Communication
// Management) and the loyalty points (TMF658 Loyalty Management) that completed and created
// orders cause. It has no dependency on the database, the broker or HTTP.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Errors the adapters map: ErrNotFound is a 404, ErrInvalidEvent an event that can never be
// processed (dead-lettered), ErrInvalidRequest a 400.
var (
	ErrNotFound       = errors.New("not found")
	ErrInvalidEvent   = errors.New("invalid event")
	ErrInvalidRequest = errors.New("invalid request")
	// ErrInsufficientPoints is a redemption of more points than the customer's balance (or than
	// the points still unexpired and unreversed): the balance never goes negative.
	ErrInsufficientPoints = errors.New("insufficient points")
)

// Ledger transaction types (TMF658 loyaltyTransaction). Points are signed: an accrual adds, every
// other type takes points away.
const (
	TxAccrual    = "accrual"
	TxReversal   = "reversal"
	TxRedemption = "redemption"
	TxExpiry     = "expiry"
)

// Transaction is one entry of a customer's points ledger. OrderID is set for an accrual and for
// the reversal and expiry of that order's points; Reference is the caller's key of a redemption
// (unique per customer, so a repeated redemption is applied once).
type Transaction struct {
	ID         string
	CustomerID string
	Type       string
	// Points is signed: positive for an accrual, negative for the others.
	Points    int64
	OrderID   string
	Reference string
	// ExpiresAt is when an accrual's unspent points expire; nil when they never do.
	ExpiresAt *time.Time
	CreatedAt time.Time
}

// Rules are the owner-tunable points rules; the zero value is the documented default.
type Rules struct {
	// Gross earns on the recurring gross amount (net plus the item's taxRate) instead of net.
	Gross bool
	// ExpiryDays is how many days after the accrual its unspent points expire; 0: never.
	ExpiryDays int
}

// ExpiresAt is when points accrued at t expire under the rules, nil when they never do.
func (r Rules) ExpiresAt(t time.Time) *time.Time {
	if r.ExpiryDays <= 0 {
		return nil
	}
	e := t.UTC().AddDate(0, 0, r.ExpiryDays)
	return &e
}

// Reversal is what reversing an order's points did.
type Reversal struct {
	// Found is false when the order never accrued points (it was cancelled before completion).
	Found bool
	// Applied is false when the reversal was already recorded (a redelivery).
	Applied bool
	// Points is what was taken back: the points of the order still unspent.
	Points int64
}

// Notification types: one message of each type per order, whatever the number of deliveries.
const (
	TypeOrderCreated   = "orderCreated"
	TypeOrderCompleted = "orderCompleted"
	TypeOrderHeld      = "orderHeld"
	TypeOrderCancelled = "orderCancelled"
	TypeOrderRejected  = "orderRejected"
)

// Message states (TMF681 state): a message is initial until the channel took it, then completed;
// one the channel refused MaxSendAttempts times is failed and is not sent again by an event.
const (
	StateInitial   = "initial"
	StateCompleted = "completed"
	StateFailed    = "failed"
)

// MaxSendAttempts is the ceiling of failed channel sends after which a message becomes failed.
// The shared consumer retries a failing handler three times, so one delivery reaches it exactly.
const MaxSendAttempts = 3

// Outcomes of Order Management's replies that this service acts on.
const (
	ResultCancelled        = "cancelled"
	ResultAlreadyCancelled = "already_cancelled"
	ResultApplied          = "applied"
	ResultAlreadyApplied   = "already_applied"
	DecisionRejected       = "rejected"
)

// ChannelLog is the messageType of the mock channel, which only writes a redacted line to the log.
const ChannelLog = "log"

// maxCustomerIDLen bounds the opaque customer id read from an event or a query string.
const maxCustomerIDLen = 128

// MaxReferenceLen bounds the caller's key of a redemption.
const MaxReferenceLen = 128

// maxPoints bounds what one order can accrue: a larger basis is a malformed price, not an order.
const maxPoints = 1_000_000_000_000

// Message is a TMF681 communication message to a customer. The receiver is the opaque customer
// id only: no name, e-mail address or phone number is stored or logged (the real channel, a
// follow-up, resolves the contact from Customer Management at send time).
type Message struct {
	ID          string
	Type        string
	ChannelType string
	State       string
	Subject     string
	Content     string
	CustomerID  string
	OrderID     string
	CreatedAt   time.Time
	SendTime    *time.Time
	// Attempts is the number of channel sends that failed.
	Attempts int
}

// NewMessage builds the (not yet sent) notification of type for the order.
func NewMessage(typ, customerID, orderID string, now time.Time) Message {
	subject, content := "Order received", "Your order "+orderID+" has been received."
	switch typ {
	case TypeOrderCompleted:
		subject, content = "Order completed", "Your order "+orderID+" is completed."
	case TypeOrderHeld:
		subject, content = "Order on hold", "Your order "+orderID+" is on hold until it has been reviewed."
	case TypeOrderCancelled:
		subject, content = "Order cancelled", "Your order "+orderID+" has been cancelled."
	case TypeOrderRejected:
		subject, content = "Order not approved", "Your order "+orderID+" was not approved."
	}
	return Message{
		ID: uuid.NewString(), Type: typ, ChannelType: ChannelLog, State: StateInitial,
		Subject: subject, Content: content, CustomerID: customerID, OrderID: orderID, CreatedAt: now.UTC(),
	}
}

// LoyaltyAccount is the points balance of one customer.
type LoyaltyAccount struct {
	ID         string
	CustomerID string
	Balance    int64
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// Accrual is the points one completed order earned; it is recorded once per order.
type Accrual struct {
	ID         string
	CustomerID string
	OrderID    string
	Points     int64
	// Basis is the recurring net amount the points were computed from, with two decimals.
	Basis    string
	Currency string
	// CreatedAt is when the order's points were accrued.
	CreatedAt time.Time
	// ExpiresAt is when the unspent points expire, nil when they never do.
	ExpiresAt *time.Time
}

// OrderEvent is what Customer Engagement reads from the order events: created (no items),
// completed (with the cart's items), held, cancelled (Result) and reviewed (Decision, Result).
// Only created and completed are known to carry a customerId; for the others it is optional and
// the use case resolves it from the order's earlier messages.
type OrderEvent struct {
	OrderID    string
	CustomerID string
	Items      json.RawMessage
	// Result and Decision are the outcome fields of evt.order.management.cancelled / .reviewed.
	Result   string
	Decision string
}

// Validate refuses an event that can never be processed: an orderId that is no UUID or a
// customerId that is too long. An empty customerId is not invalid here: the use case skips it.
func (e OrderEvent) Validate() error {
	if _, err := uuid.Parse(e.OrderID); err != nil {
		return fmt.Errorf("%w: orderId is not a UUID", ErrInvalidEvent)
	}
	if len(e.CustomerID) > maxCustomerIDLen {
		return fmt.Errorf("%w: customerId is longer than %d", ErrInvalidEvent, maxCustomerIDLen)
	}
	return nil
}

// ValidCustomerID reports whether id can name a customer in a query: not empty, not too long.
func ValidCustomerID(id string) bool { return id != "" && len(id) <= maxCustomerIDLen }

// PointsRule is the earning rule, documented in docs/ARCHITECTURE.md s.4: one point per whole
// currency unit of the order's recurring net amount (the sum over the items of the recurring unit
// price times the quantity), rounded down. A one-time fee earns nothing.
//
// The recurring unit price is the itemPrice entry of priceType recurring, else unitAmount; an item
// without either adds nothing, an item without a quantity counts once. With gross, an item's
// recurring entry that carries a taxRate (a fraction from 0 to 1) counts unit x (1 + taxRate); an
// item without one counts its net price, as the unitAmount fallback does.
func PointsRule(items json.RawMessage, gross bool) (points int64, basis, currency string, err error) {
	var list []struct {
		Quantity   *json.Number `json:"quantity"`
		UnitAmount *json.Number `json:"unitAmount"`
		Currency   string       `json:"currency"`
		ItemPrice  []struct {
			PriceType string       `json:"priceType"`
			UnitPrice *json.Number `json:"unitPrice"`
			TaxRate   *json.Number `json:"taxRate"`
		} `json:"itemPrice"`
	}
	if len(items) > 0 {
		if err := json.Unmarshal(items, &list); err != nil {
			return 0, "", "", fmt.Errorf("%w: items are not a list of objects", ErrInvalidEvent)
		}
	}
	total := new(big.Rat)
	for _, it := range list {
		price, taxRate := it.UnitAmount, (*json.Number)(nil)
		for _, p := range it.ItemPrice {
			if strings.EqualFold(p.PriceType, "recurring") && p.UnitPrice != nil {
				price, taxRate = p.UnitPrice, p.TaxRate
				break
			}
		}
		qty := big.NewRat(1, 1)
		if it.Quantity != nil {
			q, ok := new(big.Rat).SetString(it.Quantity.String())
			if !ok || q.Sign() < 0 {
				return 0, "", "", fmt.Errorf("%w: an item has an invalid quantity", ErrInvalidEvent)
			}
			qty = q
		}
		if price == nil {
			continue
		}
		unit, ok := new(big.Rat).SetString(price.String())
		if !ok || unit.Sign() < 0 {
			return 0, "", "", fmt.Errorf("%w: an item has an invalid price", ErrInvalidEvent)
		}
		if gross && taxRate != nil {
			rate, ok := new(big.Rat).SetString(taxRate.String())
			if !ok || rate.Sign() < 0 || rate.Cmp(big.NewRat(1, 1)) > 0 {
				return 0, "", "", fmt.Errorf("%w: an item has an invalid taxRate", ErrInvalidEvent)
			}
			unit.Mul(unit, rate.Add(rate, big.NewRat(1, 1)))
		}
		total.Add(total, unit.Mul(unit, qty))
		if currency == "" {
			currency = it.Currency
		}
	}
	whole := new(big.Int).Quo(total.Num(), total.Denom())
	if !whole.IsInt64() || whole.Int64() > maxPoints {
		return 0, "", "", fmt.Errorf("%w: the order amount is out of range", ErrInvalidEvent)
	}
	return whole.Int64(), total.FloatString(2), currency, nil
}
