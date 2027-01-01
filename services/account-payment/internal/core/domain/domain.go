// Package domain holds the billing account and payment entities and rules, free of any
// framework.
package domain

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"tmf/pkg/paymenttoken"
)

// TMF666 BillingAccount.state values the service uses. Every account is created active; the
// customer's lifecycle moves it: a suspended customer's account is inactive, a closed or deleted
// customer's account is closed (never removed: payments reference it).
const (
	AccountActive   = "active"
	AccountInactive = "inactive"
	AccountClosed   = "closed"
)

// AccountStateFor maps a Customer Management customer status (Active, Suspended, Closed, in any
// letter case) to the billing account state that follows it. Any other status is domain.ErrInvalid.
func AccountStateFor(customerStatus string) (string, error) {
	switch strings.ToLower(strings.TrimSpace(customerStatus)) {
	case "active":
		return AccountActive, nil
	case "suspended":
		return AccountInactive, nil
	case "closed":
		return AccountClosed, nil
	}
	return "", invalid("unknown customer status %q", customerStatus)
}

// Payment statuses (TMF676 Payment.status): the gateway captured the money (done) or refused it
// (declined). A declined payment is still a stored result: the same idempotency key returns it.
// A captured payment that was undone (the saga that took it was compensated) is voided: the money
// went back and the payment stays readable. Only a done payment can be voided.
const (
	PaymentDone     = "done"
	PaymentDeclined = "declined"
	PaymentVoided   = "voided"
	// PaymentRefunded: a captured payment whose money was given back through a refund (the order it
	// paid for was cancelled). Only a done payment can be refunded, once, in full.
	PaymentRefunded = "refunded"
)

// Limits on the free text and identifiers a request carries; they match the column sizes.
const (
	maxID          = 255
	maxMethodID    = 100
	maxName        = 255
	maxDescription = 1000
	// MaxAmountMinor is the largest payment, 999,999,999.99 in the minor unit (cents).
	MaxAmountMinor int64 = 99_999_999_999
)

// ErrInvalid marks a request that is refused for what it says (malformed or out of range).
var ErrInvalid = errors.New("invalid request")

// ErrNotFound is returned when no billing account or payment has the requested id.
var ErrNotFound = errors.New("not found")

// ErrUnknownAccount is returned by a payment capture that names a billing account that does not
// exist.
var ErrUnknownAccount = errors.New("billing account not found")

// ErrUnknownPaymentMethod is returned by a consent that names a payment method the account never
// paid with: a consent is only ever recorded for a method that is on the customer's own account.
var ErrUnknownPaymentMethod = errors.New("the payment method is not one the billing account has paid with")

// ErrConsentChanged is returned when a consent that was recorded twice at once kept being withdrawn
// between the insert and the read of the standing one: the caller records again (409 consentChanged).
var ErrConsentChanged = errors.New("the consent changed while it was being recorded; record it again")

// ErrAccountNotActive is returned by a payment capture whose billing account is inactive (the
// customer is suspended) or closed.
var ErrAccountNotActive = errors.New("the billing account is not active")

// ErrAccountExists is returned when the customer already has a billing account.
var ErrAccountExists = errors.New("the customer already has a billing account")

// ErrCustomerErased is returned when a billing account is asked for a customer that was erased
// (docs/architecture/PERSONAL_DATA.md 4.5): its data must not come back, so nothing is stored.
var ErrCustomerErased = errors.New("the customer was erased")

// ErrKeyReused is returned when an idempotency key that already captured a payment comes with a
// different request.
var ErrKeyReused = errors.New("the idempotency key was already used with a different request")

// validationError is an ErrInvalid that says what is wrong.
type validationError string

func (e validationError) Error() string        { return string(e) }
func (e validationError) Is(target error) bool { return target == ErrInvalid }

func invalid(format string, args ...any) error { return validationError(fmt.Sprintf(format, args...)) }

// stored is a timestamp at the precision and zone PostgreSQL keeps, so a value read back equals
// the value written.
func stored(t time.Time) time.Time { return t.UTC().Truncate(time.Microsecond) }

// Account is a TMF666 billing account: the place a customer's payments are booked. There is one
// per customer.
type Account struct {
	ID          string
	CustomerID  string
	Name        string
	Description string
	State       string
	// NameDerived is true while the name is the one the service made up (from the customer's name,
	// or after the customer id), false once a client chose it with POST: only a derived name
	// follows the customer's name.
	NameDerived bool
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// CleanCustomerID trims a customer id from an event and refuses a blank or over-long one
// (domain.ErrInvalid): no account can exist for it.
func CleanCustomerID(customerID string) (string, error) {
	customerID = strings.TrimSpace(customerID)
	switch {
	case customerID == "":
		return "", invalid("the account needs a customer: relatedParty with role customer and an id")
	case len(customerID) > maxID:
		return "", invalid("the customer id is longer than %d characters", maxID)
	}
	return customerID, nil
}

// NewAccount validates and builds the billing account of customerID. A blank name defaults to one
// naming the customer, and that name is derived (Account.NameDerived).
func NewAccount(customerID, name, description string, now time.Time) (Account, error) {
	customerID, err := CleanCustomerID(customerID)
	if err != nil {
		return Account{}, err
	}
	name = strings.TrimSpace(name)
	switch {
	case len(name) > maxName:
		return Account{}, invalid("the name is longer than %d characters", maxName)
	case len(description) > maxDescription:
		return Account{}, invalid("the description is longer than %d characters", maxDescription)
	}
	derived := name == ""
	if derived {
		name = "Billing account of customer " + customerID
	}
	t := stored(now)
	return Account{
		ID: uuid.NewString(), CustomerID: customerID, Name: name, Description: description,
		State: AccountActive, NameDerived: derived, CreatedAt: t, UpdatedAt: t,
	}, nil
}

// BillingAccountNameFor is the name of the account that is created for a customer from its created
// event: "Billing account of <customer name>", cut on a character boundary to the column's size so a
// customer with a very long name still gets an account. It is empty when the customer has no name
// (NewAccount then names the account after the customer id).
func BillingAccountNameFor(customerName string) string {
	customerName = strings.TrimSpace(customerName)
	if customerName == "" {
		return ""
	}
	name := "Billing account of " + customerName
	for len(name) > maxName {
		_, size := utf8.DecodeLastRuneInString(name)
		name = name[:len(name)-size]
	}
	return strings.TrimSpace(name)
}

var amountPattern = regexp.MustCompile(`^(\d{1,9})(?:\.(\d{1,2}))?$`)

// ParseAmount converts a decimal amount such as "12.5" to its minor unit (1250). Only a plain
// decimal with at most two fraction digits is accepted: money is never parsed through a float, and
// a value that needs rounding is refused instead of rounded.
func ParseAmount(value string) (int64, error) {
	m := amountPattern.FindStringSubmatch(value)
	if m == nil {
		return 0, invalid("the amount value must be a positive decimal with at most 9 integer and 2 fraction digits")
	}
	var minor int64
	for _, c := range m[1] + (m[2] + "00")[:2] {
		minor = minor*10 + int64(c-'0')
	}
	if minor == 0 {
		return 0, invalid("the amount must be greater than zero")
	}
	return minor, nil
}

var currencyPattern = regexp.MustCompile(`^[A-Z]{3}$`)

// CaptureRequest is a request to capture a payment against a billing account.
type CaptureRequest struct {
	AccountID       string
	IdempotencyKey  string
	Name            string
	Description     string
	PaymentMethodID string
	// Currency is the ISO 4217 code of the amount.
	Currency string
	// AmountMinor is the amount in the minor unit of Currency (cents).
	AmountMinor int64
	// BillID is the Billing and Invoicing customer bill (a UUID) this payment pays, empty for a
	// payment that names none (the checkout payment, which Billing links through its saga id).
	// Billing allocates the payment to that bill; this service only stores the reference.
	BillID string
	// OffSession is true when the platform charges without the customer present: the recurring
	// collection of a bill with the payment method on file (merchant-initiated, no checkout, no
	// challenge screen). The gateway needs to know (docs/interfaces/external/payment-gateway.md
	// s.4a): a provider treats such a charge differently from the customer's own checkout.
	OffSession bool
}

func printable(s string) bool {
	for _, c := range s {
		if c < 0x21 || c > 0x7e {
			return false
		}
	}
	return true
}

// Validate refuses a request that no gateway should see. The key and the payment method id are
// identifiers: visible ASCII, no blanks.
func (r CaptureRequest) Validate() error {
	switch {
	case r.IdempotencyKey == "" || len(r.IdempotencyKey) > maxID || !printable(r.IdempotencyKey):
		return invalid("the Idempotency-Key must be 1-%d visible ASCII characters", maxID)
	case r.PaymentMethodID == "" || len(r.PaymentMethodID) > maxMethodID || !printable(r.PaymentMethodID):
		return invalid("paymentMethod.id must be 1-%d visible ASCII characters", maxMethodID)
	case paymenttoken.LooksLikeCardNumber(r.PaymentMethodID):
		// PCI: the platform never takes a card number, whichever route (REST or saga) brought it.
		return invalid("paymentMethod.id must be the provider's token for the method, never a card number")
	case !currencyPattern.MatchString(r.Currency):
		return invalid("amount.unit must be an ISO 4217 code such as EUR")
	case r.AmountMinor <= 0 || r.AmountMinor > MaxAmountMinor:
		return invalid("the amount must be greater than zero and at most %d.%02d", MaxAmountMinor/100, MaxAmountMinor%100)
	case len(r.Name) > maxName:
		return invalid("the name is longer than %d characters", maxName)
	case len(r.Description) > maxDescription:
		return invalid("the description is longer than %d characters", maxDescription)
	case r.BillID != "" && !isUUID(r.BillID):
		return invalid("the customer bill reference (paymentItem.item.id) must be a UUID")
	}
	return nil
}

// Hash fingerprints what the request asks for, so a retry (same key, same request) is told apart
// from a key reused for something else. The key itself is the lookup, not part of the print.
//
// The bill reference joins the print only when there is one, so the fingerprint of a payment stored
// before the reference existed (or made without one) is unchanged and its retries still replay.
func (r CaptureRequest) Hash() string {
	// Marshalling strings and an integer cannot fail; the JSON encoding keeps the fields apart.
	fields := []any{r.AccountID, r.Name, r.Description, r.PaymentMethodID, r.Currency, r.AmountMinor}
	if r.BillID != "" {
		fields = append(fields, r.BillID)
	}
	if r.OffSession {
		fields = append(fields, "offSession")
	}
	b, _ := json.Marshal(fields)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// GatewayResult is what the payment gateway answers to a capture.
type GatewayResult struct {
	// Approved is true when the money was captured.
	Approved bool
	// Reference is the gateway's own id of the transaction (TMF676 authorizationCode).
	Reference string
	// DeclineReason says why a capture was refused; empty when Approved.
	DeclineReason string
}

// Payment is a TMF676 payment: the stored result of a capture.
type Payment struct {
	ID               string
	AccountID        string
	IdempotencyKey   string
	RequestHash      string
	Name             string
	Description      string
	PaymentMethodID  string
	Currency         string
	AmountMinor      int64
	Status           string
	GatewayReference string
	DeclineReason    string
	PaymentDate      time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
	// VoidedAt is when a done payment was voided; the zero time otherwise.
	VoidedAt time.Time
	// RefundedAt and RefundReference are when a done payment was refunded and the gateway's id
	// of that refund; zero and empty otherwise.
	RefundedAt      time.Time
	RefundReference string
	// BillID is the customer bill the payment pays, empty when it names none.
	BillID string
}

// NewPayment builds the payment that records the gateway's answer to req.
func NewPayment(req CaptureRequest, res GatewayResult, now time.Time) Payment {
	t := stored(now)
	p := Payment{
		ID: uuid.NewString(), AccountID: req.AccountID, IdempotencyKey: req.IdempotencyKey, RequestHash: req.Hash(),
		Name: req.Name, Description: req.Description, PaymentMethodID: req.PaymentMethodID,
		Currency: req.Currency, AmountMinor: req.AmountMinor, BillID: req.BillID, Status: PaymentDone,
		GatewayReference: res.Reference, DeclineReason: res.DeclineReason,
		PaymentDate: t, CreatedAt: t, UpdatedAt: t,
	}
	if !res.Approved {
		p.Status = PaymentDeclined
	}
	return p
}

// RefundRequest asks the gateway to give back money of a captured payment. Like a capture it is
// identified by (AccountID, IdempotencyKey): asking again with the pair returns the first answer
// and refunds nothing more.
type RefundRequest struct {
	AccountID string
	// IdempotencyKey is the refund's own key (RefundKeyFor), not the capture's.
	IdempotencyKey string
	// PaymentReference is the gateway's reference of the capture (Payment.GatewayReference).
	PaymentReference string
	Currency         string
	// AmountMinor is the amount to give back in the minor unit; the sum of the refunds of one
	// capture must not exceed it. A cancelled order refunds its payment in full.
	AmountMinor int64
	// Reason is a short code for the provider's records (domain.RefundReasonOrderCancelled).
	Reason string
}

// RefundReasonOrderCancelled is the Reason of the refund a cancelled product order causes.
const RefundReasonOrderCancelled = "OrderCancelled"

// RefundReasonOperator is the Reason of the refund an authenticated operator makes of a bill
// payment. It is a fixed code, never the operator's free text: the refund's gateway idempotency
// key is derived from the payment and the request must be the same on every repeat.
const RefundReasonOperator = "OperatorRefund"

// ErrNotBillPayment is returned when an operator refund names a payment that pays no customer bill
// (a checkout payment, which the order's own cancel gives back under the saga's lock).
var ErrNotBillPayment = errors.New("the payment does not pay a customer bill")

// ErrNotRefundable is returned when an operator refund names a payment that is not captured and
// not already refunded (declined, or voided).
var ErrNotRefundable = errors.New("the payment was not captured, or was voided, so there is nothing to refund")

// ErrNoPaymentMethod is returned by the collection of a bill when the billing account has no
// payment method on file: nothing was ever captured on it, so there is nothing to charge. It is a
// definite answer; a customer who gives a method (a new checkout) makes the next collection possible.
var ErrNoPaymentMethod = errors.New("the billing account has no payment method on file")

// The outcomes of an operator refund of a bill payment.
const (
	// BillRefunded: the money was given back by this call.
	BillRefunded = "refunded"
	// BillAlreadyRefunded: an earlier call (or a retry of this one) already gave it back.
	BillAlreadyRefunded = "already_refunded"
)

// BillRefundResult is the outcome of an operator refund: the refunded payment (also on
// BillAlreadyRefunded) and the customer whose billing account it was booked on, which is the key
// Billing and Invoicing names the account by.
type BillRefundResult struct {
	Outcome    string
	Payment    Payment
	CustomerID string
}

// RefundKeyFor is the idempotency key of the refund of a payment: derived from the payment id, so
// every repeat of the refund of one payment (a redelivered event, a retry after a failed commit)
// asks the gateway with the same key.
func RefundKeyFor(paymentID string) string { return "refund-" + paymentID }

// Hash fingerprints what the refund asks for, so a repeat is told apart from a key reused for
// another request.
func (r RefundRequest) Hash() string {
	b, _ := json.Marshal([]any{r.AccountID, r.PaymentReference, r.Currency, r.AmountMinor, r.Reason})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// RefundResult is what the gateway answers to a refund. A refusal (Refunded false, with a reason)
// is a definite answer, never an error.
type RefundResult struct {
	Refunded      bool
	Reference     string
	DeclineReason string
}

// ErrRefundDeclined is returned (wrapped, with the gateway's reason) when the gateway definitely
// refuses to give the money back: retrying cannot help, an operator must.
var ErrRefundDeclined = errors.New("the payment gateway declined the refund")

// FormatAmount is the decimal text of an amount in the minor unit with two fraction digits (3630 is
// "36.30"), the inverse of ParseAmount.
func FormatAmount(minor int64) string { return fmt.Sprintf("%d.%02d", minor/100, minor%100) }

func isUUID(s string) bool {
	_, err := uuid.Parse(s)
	return err == nil
}

// RefundedEventBody is the body of evt.payment.refunded (docs/interfaces/account-payment.json)
// shared by the refund of a cancelled order and the operator's refund of a bill payment: the
// payment, the result and the refund's amount and reference, and the account the money was booked
// on, so a consumer knows whose payments changed without reading the payment back. billingAccountId
// is this service's billing account; customerId is the customer, which is how Billing and
// Invoicing names the same account. customerId is left out when it is not known (an order event
// without one); billId only when the payment pays a bill.
func RefundedEventBody(p Payment, result, customerID string) map[string]any {
	body := map[string]any{
		"paymentId": p.ID, "billingAccountId": p.AccountID, "result": result,
		"amount":    map[string]string{"value": FormatAmount(p.AmountMinor), "currency": p.Currency},
		"reference": p.RefundReference,
	}
	if customerID != "" {
		body["customerId"] = customerID
	}
	if p.BillID != "" {
		body["billId"] = p.BillID
	}
	return body
}

// BillKeyFor is the idempotency key of the collection of a bill: derived from the bill id alone, so
// every repeat of one bill's collection (a redelivery, a restart in the middle of the charge, a
// second replica) asks with the same key and is charged once.
func BillKeyFor(billID string) string { return "bill-" + billID }

// collectName is the name of the payment that collects a bill.
const collectName = "Bill"

// CollectRequest is the collection of one issued bill: the platform charges the amount due with the
// payment method the billing account has on file, once per bill.
type CollectRequest struct {
	// CustomerID is the customer whose billing account is charged (Billing and Invoicing names its
	// account by the customer id).
	CustomerID string
	// BillID is the Billing and Invoicing customer bill (a UUID); it is the idempotency key's base.
	BillID string
	// Currency is the ISO 4217 code of the amount.
	Currency string
	// AmountMinor is the amount due in the minor unit of Currency.
	AmountMinor int64
	// BillIssuedAt is when the bill was issued: the customer's consent must have been given at or
	// before it (ConsentFor), so a bill issued before the customer agreed is never charged.
	BillIssuedAt time.Time
}

// Validate refuses a collection that no gateway should see.
func (r CollectRequest) Validate() error {
	if _, err := CleanCustomerID(r.CustomerID); err != nil {
		return err
	}
	if !isUUID(r.BillID) {
		return invalid("the customer bill reference must be a UUID")
	}
	if r.BillIssuedAt.IsZero() {
		return invalid("the time the bill was issued is required")
	}
	return nil
}

// CaptureRequestFor is the off-session capture of the collection on the account, with the method
// on file. The amount, currency and method are validated by CaptureRequest.Validate.
func (r CollectRequest) CaptureRequestFor(accountID, paymentMethodID string) CaptureRequest {
	return CaptureRequest{
		AccountID: accountID, IdempotencyKey: BillKeyFor(r.BillID), Name: collectName,
		Description: "Customer bill " + r.BillID, PaymentMethodID: paymentMethodID,
		Currency: r.Currency, AmountMinor: r.AmountMinor, BillID: r.BillID, OffSession: true,
	}
}
