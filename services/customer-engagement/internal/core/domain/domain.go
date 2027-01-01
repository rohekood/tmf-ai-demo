// Package domain is the model of Customer Engagement: the notifications (TMF681 Communication
// Management) and the loyalty points (TMF658 Loyalty Management) that completed and created
// orders cause. It has no dependency on the database, the broker or HTTP.
package domain

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/erasure"
)

// Errors the adapters map: ErrNotFound is a 404, ErrInvalidEvent an event that can never be
// processed (dead-lettered), ErrInvalidRequest a 400.
var (
	ErrNotFound       = errors.New("not found")
	ErrInvalidEvent   = errors.New("invalid event")
	ErrInvalidRequest = errors.New("invalid request")
	// ErrResendInProgress is a resend of a message another resend holds right now: a 409. The
	// message is sent by that one, so this one sends nothing.
	ErrResendInProgress = errors.New("a resend of the message is in progress")
	// ErrSendFailed is a resend the channel refused: a 502. The message is failed again.
	ErrSendFailed = errors.New("the channel refused the message")
	// ErrInsufficientPoints is a redemption of more points than the customer's balance (or than
	// the points still unexpired and unreversed): the balance never goes negative.
	ErrInsufficientPoints = errors.New("insufficient points")
	// ErrRedemptionTooLarge is a redemption that would pay for more of the order than the
	// configured maximum share (Rules.MaxShareBP).
	ErrRedemptionTooLarge = errors.New("redemption exceeds the maximum share of the order")
	// ErrUnclassifiedCustomer is a customer the points basis cannot be decided for: unknown to
	// Customer Management, or with a party type that is neither Individual nor Organization. The
	// event is dead-lettered (never guessed at) and replayed once the customer is fixed.
	ErrUnclassifiedCustomer = errors.New("customer is neither B2C nor B2B")
	// ErrUnknownVAT is a B2C order with a priced item whose VAT rate is unknown (no taxRate, or
	// priced by unitAmount only). It always comes together with ErrInvalidEvent.
	ErrUnknownVAT = errors.New("the VAT rate of a priced item is unknown")
	// ErrCustomerLookup is a failure of the Customer Management query itself (no answer, an
	// unreadable or erroneous reply), as opposed to an answer that says the customer is unknown.
	ErrCustomerLookup = errors.New("customer lookup failed")
	// ErrNoContact is a customer the channel has no address for (Customer Management records no
	// usable e-mail): a definite failure of the send, never a retry that could help.
	ErrNoContact = errors.New("the customer has no usable contact")
	// ErrReplayInProgress is a replay of an order another replay holds right now: a 409. That
	// replay credits the order, so this one does nothing.
	ErrReplayInProgress = errors.New("a replay of the order is in progress")
)

// Customer types: the points basis depends on them (B2C earns on the gross amount, B2B on the net).
const (
	CustomerB2C = "B2C"
	CustomerB2B = "B2B"
)

// CustomerType classifies a customer from the party type Customer Management records: an
// Individual is a consumer (B2C), an Organization a business (B2B). Anything else, including no
// party type at all, is ErrUnclassifiedCustomer: the basis is not guessed.
func CustomerType(partyType string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(partyType)) {
	case "individual":
		return CustomerB2C, nil
	case "organization":
		return CustomerB2B, nil
	}
	return "", ErrUnclassifiedCustomer
}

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

// Defaults of the redemption rules (owner, 2026-12-26): one point is worth 0.01 of the order's
// currency, and points may pay for at most half of an order.
const (
	DefaultPointValueMicro = 10_000 // 0.01 in millionths of a currency unit
	DefaultMaxShareBP      = 5_000  // 50% in basis points
	// MicroPerUnit is the fixed-point scale of amounts and point values: millionths.
	MicroPerUnit = 1_000_000
)

// Rules are the owner-tunable points rules; the zero value is the documented default. Which
// amount points are earned on is not a rule but the customer's type (CustomerB2C: gross,
// CustomerB2B: net).
type Rules struct {
	// ExpiryDays is how many days after the accrual its unspent points expire; 0: never.
	ExpiryDays int
	// PointValueMicro is what one point is worth when redeemed, in millionths of the order's
	// currency; 0 means DefaultPointValueMicro.
	PointValueMicro int64
	// MaxShareBP is the largest share of an order points may pay for, in basis points (1-10000);
	// 0 means DefaultMaxShareBP.
	MaxShareBP int64
}

// PointValue is the value of one point in millionths of a currency unit.
func (r Rules) PointValue() int64 {
	if r.PointValueMicro <= 0 {
		return DefaultPointValueMicro
	}
	return r.PointValueMicro
}

// MaxShare is the largest share of an order points may pay for, in basis points.
func (r Rules) MaxShare() int64 {
	if r.MaxShareBP <= 0 {
		return DefaultMaxShareBP
	}
	return r.MaxShareBP
}

// RedemptionLimit is what points may pay for on an order of a given amount.
type RedemptionLimit struct {
	// MaxPoints is the most points the order can be paid with (rounded down).
	MaxPoints int64
	// MaxDiscount is the money MaxPoints are worth, rounded down to the currency's minor unit.
	MaxDiscount string
}

// Limit is the most points an order of orderAmount (a decimal string, up to six decimals) in the
// given ISO 4217 currency may be paid with: floor(orderAmount x max share / point value). The
// money value of those points is rounded down to the currency's minor unit.
func (r Rules) Limit(orderAmount, currency string) (RedemptionLimit, error) {
	if _, err := MinorUnits(currency); err != nil {
		return RedemptionLimit{}, err
	}
	micro, err := ParseMicro(orderAmount)
	if err != nil || micro <= 0 {
		return RedemptionLimit{}, fmt.Errorf("%w: orderAmount must be a positive decimal", ErrInvalidRequest)
	}
	// micro x share / 10000 is the money cap; dividing by the point value gives points. In big
	// integers so the product cannot wrap; the quotient is at most the amount in micro (a share of
	// at most 10000 bp, a value of at least one micro), which ParseMicro keeps below 1e18.
	limit := new(big.Int).Mul(big.NewInt(micro), big.NewInt(r.MaxShare()))
	points := limit.Quo(limit, new(big.Int).Mul(big.NewInt(10_000), big.NewInt(r.PointValue())))
	return RedemptionLimit{MaxPoints: points.Int64(), MaxDiscount: r.Discount(points.Int64(), currency)}, nil
}

// Discount is what points are worth as money in the currency, rounded down to its minor unit
// (never up: the customer is never given more than the points are worth) and written with exactly
// that many decimals ("999" for yen, "0.99" for euro, "0.999" for Kuwaiti dinar, "0.0012" for the
// Chilean unit of account). A currency that is no ISO 4217 code is written with two decimals.
func (r Rules) Discount(points int64, currency string) string {
	exp, err := MinorUnits(currency)
	if err != nil {
		exp = 2
	}
	v := new(big.Int).Mul(big.NewInt(points), big.NewInt(r.PointValue()))
	return FormatMoney(v, exp)
}

// zeroDecimal, threeDecimal and fourDecimal are the ISO 4217 currencies whose minor unit is not
// 1/100 (the rest, including any code not listed, have two decimals).
var (
	zeroDecimal = map[string]bool{"BIF": true, "CLP": true, "DJF": true, "GNF": true, "ISK": true, "JPY": true,
		"KMF": true, "KRW": true, "PYG": true, "RWF": true, "UGX": true, "UYI": true, "VND": true,
		"VUV": true, "XAF": true, "XOF": true, "XPF": true}
	threeDecimal = map[string]bool{"BHD": true, "IQD": true, "JOD": true, "KWD": true, "LYD": true,
		"OMR": true, "TND": true}
	fourDecimal = map[string]bool{"CLF": true, "UYW": true}
)

// MinorUnits is the number of decimals of the currency (an ISO 4217 alphabetic code: three
// capital letters): 0 for JPY, 3 for KWD, 4 for CLF and UYW, 2 otherwise.
func MinorUnits(currency string) (int, error) {
	if len(currency) != 3 {
		return 0, fmt.Errorf("%w: currency must be an ISO 4217 code", ErrInvalidRequest)
	}
	for _, c := range currency {
		if c < 'A' || c > 'Z' {
			return 0, fmt.Errorf("%w: currency must be an ISO 4217 code", ErrInvalidRequest)
		}
	}
	switch {
	case zeroDecimal[currency]:
		return 0, nil
	case threeDecimal[currency]:
		return 3, nil
	case fourDecimal[currency]:
		return 4, nil
	}
	return 2, nil
}

// ParseMicro reads a non-negative decimal ("12", "12.5", "0.0001") of at most six decimals into
// millionths. Signs, exponents, separators and anything that does not fit an int64 are refused.
func ParseMicro(s string) (int64, error) {
	whole, frac, _ := strings.Cut(s, ".")
	if whole == "" || len(whole) > 12 || len(frac) > 6 || strings.Contains(s, ".") && frac == "" {
		return 0, fmt.Errorf("%w: %q is not a decimal", ErrInvalidRequest, s)
	}
	for _, c := range whole + frac {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%w: %q is not a decimal", ErrInvalidRequest, s)
		}
	}
	frac += strings.Repeat("0", 6-len(frac))
	w, _ := strconv.ParseInt(whole, 10, 64)
	f, _ := strconv.ParseInt(frac, 10, 64)
	return w*MicroPerUnit + f, nil
}

// FormatMoney writes millionths as a decimal string of exactly exp decimals (0 to 6), the value
// truncated (rounded down) to them.
func FormatMoney(micro *big.Int, exp int) string {
	q, r := new(big.Int).QuoRem(micro, big.NewInt(MicroPerUnit), new(big.Int))
	if exp == 0 {
		return q.String()
	}
	return q.String() + "." + fmt.Sprintf("%06d", r.Int64())[:exp]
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

// Notification types: one message of each type per order (and TypeBillIssued one per bill),
// whatever the number of deliveries.
const (
	TypeOrderCreated   = "orderCreated"
	TypeOrderCompleted = "orderCompleted"
	TypeOrderHeld      = "orderHeld"
	TypeOrderCancelled = "orderCancelled"
	TypeOrderRejected  = "orderRejected"
	// TypeBillIssued tells the customer a new bill was made (evt.bill.issued).
	TypeBillIssued = "billIssued"
	// TypeAppointmentBooked and TypeAppointmentCompleted tell the customer their installation visit
	// was booked (evt.appointment.booked) and done (evt.workorder.completed): one message per
	// appointment and type.
	TypeAppointmentBooked    = "appointmentBooked"
	TypeAppointmentCompleted = "appointmentCompleted"
)

// Message states (TMF681 state): a message is initial until a sender claims it (inProgress, saved
// before the channel is called), then completed once the channel took it; one the channel refused
// MaxSendAttempts times is failed and is not sent again by an event. A claim that is never settled
// (the process died between the send and the mark) stays inProgress and is sent by nobody until an
// operator resends it once StaleClaim has passed: at most once, never a second send by accident.
const (
	StateInitial    = "initial"
	StateInProgress = "inProgress"
	StateCompleted  = "completed"
	StateFailed     = "failed"
)

// StaleClaim is how long an inProgress claim is respected: a send is bounded far below it
// (usecase.DefaultSendTimeout), so an older claim belongs to a sender that died, and an operator's
// resend may take it over (accepting that the first send may have reached the customer).
const StaleClaim = 5 * time.Minute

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

// ChannelLog is the messageType of the mock channel, which only writes a redacted line to the log;
// ChannelEmail the messageType of the e-mail (SMTP) channel.
const (
	ChannelLog   = "log"
	ChannelEmail = "email"
)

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
	// OrderID is the order of an order notification, BillID the bill of a bill notification and
	// AppointmentID the appointment of an appointment notification: exactly one of them is set.
	OrderID       string
	BillID        string
	AppointmentID string
	CreatedAt     time.Time
	SendTime      *time.Time
	// Attempts is the number of channel sends that failed.
	Attempts int
	// ClaimedAt is when the current sender claimed the message (state inProgress only).
	ClaimedAt *time.Time
}

// Ref names what the message is about, for a log line: the key and the id of its order, bill or
// appointment.
func (m Message) Ref() (key, id string) {
	if m.BillID != "" {
		return "billId", m.BillID
	}
	if m.AppointmentID != "" {
		return "appointmentId", m.AppointmentID
	}
	return "orderId", m.OrderID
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

// BillEvent is what Customer Engagement reads from evt.bill.issued (docs/interfaces/billing-invoicing.json):
// the bill's id, its customer (opaque id, no contact), period, currency, amounts as decimal text
// and the bill date. There is no due date: Billing has no payment terms, so the notification
// states none.
type BillEvent struct {
	BillID     string
	CustomerID string
	Period     string
	Currency   string
	Gross      string
	AmountDue  string
	BillDate   string
}

// Validate refuses an event that can never be processed: everything the notification text is built
// from is checked, so that nothing but a bill id, a period, a currency code, two amounts and a date
// is ever put in a message.
func (e BillEvent) Validate() error {
	if _, err := uuid.Parse(e.BillID); err != nil {
		return fmt.Errorf("%w: billId is not a UUID", ErrInvalidEvent)
	}
	if !ValidCustomerID(e.CustomerID) {
		return fmt.Errorf("%w: customerId is empty or longer than %d", ErrInvalidEvent, maxCustomerIDLen)
	}
	if _, err := time.Parse("2006-01", e.Period); err != nil {
		return fmt.Errorf("%w: period is not YYYY-MM", ErrInvalidEvent)
	}
	if !currencyCode.MatchString(e.Currency) {
		return fmt.Errorf("%w: currency is not an ISO 4217 code", ErrInvalidEvent)
	}
	for _, amount := range []string{e.Gross, e.AmountDue} {
		if _, err := ParseMicro(amount); err != nil {
			return fmt.Errorf("%w: an amount is not a non-negative decimal", ErrInvalidEvent)
		}
	}
	if _, err := time.Parse(time.RFC3339, e.BillDate); err != nil {
		return fmt.Errorf("%w: billDate is not an RFC 3339 time", ErrInvalidEvent)
	}
	return nil
}

var currencyCode = regexp.MustCompile(`^[A-Z]{3}$`)

// NewBillMessage builds the (not yet sent) notification of a validated bill event. It carries the
// bill id (the customer's reference), the period, the total, the amount due and the bill date: no
// due date (Billing has none) and no link (there is no customer-facing bill page yet).
func NewBillMessage(e BillEvent, now time.Time) Message {
	return Message{
		ID: uuid.NewString(), Type: TypeBillIssued, ChannelType: ChannelLog, State: StateInitial,
		Subject: "New bill",
		Content: "Your bill " + e.BillID + " for " + e.Period + " is ready. Total " + e.Gross + " " + e.Currency +
			", amount due " + e.AmountDue + " " + e.Currency + ". Bill date " + e.BillDate + ".",
		CustomerID: e.CustomerID, BillID: e.BillID, CreatedAt: now.UTC(),
	}
}

// AppointmentEvent is what Customer Engagement reads from evt.appointment.booked and
// evt.workorder.completed (ex.domain.workforce, published by services/appointment): the appointment
// (the key of the notification), its customer and order when the event names them (a visit booked
// by hand has neither; evt.workorder.completed never carries the customer) and, for a booking, the
// slot.
type AppointmentEvent struct {
	AppointmentID string
	CustomerID    string
	OrderID       string
	Start         time.Time
	End           time.Time
}

// Validate refuses an event that can never be processed: an appointment id that is no UUID, a
// customer id that is too long and, when the text needs the slot (a booking), a slot that is not a
// real interval. An order id that is no UUID is not invalid: a visit booked by hand may carry any
// reference, which is then no order to look the customer up by (see ValidOrderRef).
func (e AppointmentEvent) Validate(needSlot bool) error {
	if _, err := uuid.Parse(e.AppointmentID); err != nil {
		return fmt.Errorf("%w: appointment id is not a UUID", ErrInvalidEvent)
	}
	if len(e.CustomerID) > maxCustomerIDLen {
		return fmt.Errorf("%w: customerId is longer than %d", ErrInvalidEvent, maxCustomerIDLen)
	}
	if needSlot && (e.Start.IsZero() || !e.End.After(e.Start)) {
		return fmt.Errorf("%w: the slot does not start before it ends", ErrInvalidEvent)
	}
	return nil
}

// ValidOrderRef reports whether the event's order id can name an order of this platform (a UUID).
func (e AppointmentEvent) ValidOrderRef() bool {
	_, err := uuid.Parse(e.OrderID)
	return err == nil
}

// NewAppointmentMessage builds the (not yet sent) notification of type (TypeAppointmentBooked or
// TypeAppointmentCompleted) for the appointment. The text names the appointment id (the customer's
// reference) and, for a booking, the slot in UTC; no technician, place or contact is put in it.
func NewAppointmentMessage(typ, customerID string, e AppointmentEvent, now time.Time) Message {
	subject, content := "Appointment booked", "Your installation appointment "+e.AppointmentID+" is booked for "+
		e.Start.UTC().Format(time.RFC3339)+" to "+e.End.UTC().Format(time.RFC3339)+"."
	if typ == TypeAppointmentCompleted {
		subject, content = "Appointment completed", "Your installation appointment "+e.AppointmentID+" is completed."
	}
	return Message{
		ID: uuid.NewString(), Type: typ, ChannelType: ChannelLog, State: StateInitial,
		Subject: subject, Content: content, CustomerID: customerID, AppointmentID: e.AppointmentID, CreatedAt: now.UTC(),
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
	// Basis is the recurring amount the points were computed from, with two decimals: gross
	// (VAT included, where the item carries a taxRate) for a B2C customer, net for a B2B one.
	Basis string
	// CustomerType is the customer's type at accrual (CustomerB2C or CustomerB2B), which decided
	// the basis.
	CustomerType string
	Currency     string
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

// CanonicalCustomerID is the one form of a customer id the service stores and compares: trimmed,
// and for a uuid the lowercase hyphenated form (erasure.CanonicalCustomerID, the form the token
// claim is brought to); any other id is only trimmed. Every id read from an event or a request is
// brought to it, and the database function canonical_customer_id (migration 000008) computes the
// same on every write, so a record is never stored under a spelling its own customer cannot read.
func CanonicalCustomerID(id string) string {
	return erasure.CanonicalCustomerID(strings.TrimSpace(id))
}

// ValidCustomerID reports whether id can name a customer in a query: not empty, not too long.
func ValidCustomerID(id string) bool { return id != "" && len(id) <= maxCustomerIDLen }

// PointsRule is the earning rule, documented in docs/ARCHITECTURE.md s.4: one point per whole
// currency unit of the order's recurring amount (the sum over the items of the recurring unit
// price times the quantity), rounded down: gross for a B2C customer, net for a B2B one (gross is
// the parameter). A one-time fee earns nothing.
//
// The recurring unit price is the itemPrice entry of priceType recurring, else unitAmount; an item
// without either adds nothing, an item without a quantity counts once. With gross, an item's
// recurring entry that carries a taxRate (a fraction from 0 to 1, an explicit 0 included) counts
// unit x (1 + taxRate). A priced item (a price above 0) whose VAT rate is unknown (the entry has no
// taxRate, or the item is priced by unitAmount only) is ErrInvalidEvent for a gross customer: the
// rate comes from the catalog tax category and an unknown one is never guessed as 0%, so nothing
// is credited on it. With net (B2B) the taxRate is never read.
func PointsRule(items json.RawMessage, gross bool) (points int64, basis, currency string, err error) {
	var list []struct {
		ID         string       `json:"id"`
		OfferingID string       `json:"offeringId"`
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
		if gross && taxRate == nil && unit.Sign() > 0 {
			return 0, "", "", fmt.Errorf("%w: %w: item %s (offering %s) has a price but no taxRate, so no gross amount can be decided",
				ErrInvalidEvent, ErrUnknownVAT, it.ID, it.OfferingID)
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

// Why a completed event was dead-lettered, as the operator sees it. Only the first three are the
// causes an operator can fix and replay; invalid_event (the items cannot be priced at all) and
// other (a database failure, a failed notification) are kept so the order is not lost from view.
const (
	ReasonUnclassifiedCustomer = "unclassified_customer"
	ReasonUnknownVAT           = "unknown_vat"
	ReasonCustomerLookupFailed = "customer_lookup_failed"
	ReasonInvalidEvent         = "invalid_event"
	ReasonOther                = "other"
)

// ReasonOf names why err dead-lettered a completed event.
func ReasonOf(err error) string {
	switch {
	case errors.Is(err, ErrUnclassifiedCustomer):
		return ReasonUnclassifiedCustomer
	case errors.Is(err, ErrUnknownVAT):
		return ReasonUnknownVAT
	case errors.Is(err, ErrCustomerLookup):
		return ReasonCustomerLookupFailed
	case errors.Is(err, ErrInvalidEvent):
		return ReasonInvalidEvent
	}
	return ReasonOther
}

// ValidReason reports whether r is one of the reasons.
func ValidReason(r string) bool {
	switch r {
	case ReasonUnclassifiedCustomer, ReasonUnknownVAT, ReasonCustomerLookupFailed, ReasonInvalidEvent, ReasonOther:
		return true
	}
	return false
}

// Dead-letter states: a completed event waits for an operator until its order accrued.
const (
	DeadLetterOpen    = "dead_lettered"
	DeadLetterAccrued = "accrued"
)

// DeadLetter is a completed-order event the consumer gave up on, kept so an operator can see why
// and replay it by order id. It holds what the accrual needs: the order, its customer and items.
type DeadLetter struct {
	OrderID    string
	CustomerID string
	Items      json.RawMessage
	Reason     string
	// Detail is the error that last refused the order (ids only, no contact).
	Detail         string
	State          string
	DeadLetteredAt time.Time
	// Replays counts the operator's replays that ran; ReplayedAt is the last of them.
	Replays    int
	ReplayedAt *time.Time
}

// Event is the completed event the dead letter keeps.
func (d DeadLetter) Event() OrderEvent {
	return OrderEvent{OrderID: d.OrderID, CustomerID: d.CustomerID, Items: d.Items}
}

// Replay is the outcome of an operator's replay: the dead letter afterwards, and whether this
// replay credited the order (false for a no-op: it had accrued already).
type Replay struct {
	DeadLetter DeadLetter
	Credited   bool
	Points     int64
}

// ReplayRefused is a replay that still cannot credit the order. The dead letter stays open with
// the (possibly new) reason; the operator fixes it upstream and replays again.
type ReplayRefused struct {
	Reason string
	Err    error
}

func (e *ReplayRefused) Error() string { return "replay refused (" + e.Reason + "): " + e.Err.Error() }
func (e *ReplayRefused) Unwrap() error { return e.Err }
