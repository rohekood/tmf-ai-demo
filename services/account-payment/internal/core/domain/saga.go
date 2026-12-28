package domain

import (
	"regexp"
	"strings"
)

// The saga's payment step (docs/interfaces/billing.json): the checkout saga asks for a payment
// with cmd.payment.transaction.authorize and undoes it with cmd.payment.void. The saga id is the
// idempotency key of the capture and of the void.

// Decline reasons of evt.payment.transaction.declined. The two the gateway gives are in the
// payment's StatusReason as well.
const (
	// DeclineInvalidAmount: the amount is missing, negative or not a decimal with at most two
	// fraction digits (zero is a free cart and is authorised without a capture).
	DeclineInvalidAmount = "InvalidAmount"
	// DeclineInvalidRequest: the command is refused for what it says (no currency, no payment
	// method token, a field too long, an amount beyond the maximum).
	DeclineInvalidRequest = "InvalidRequest"
	// DeclineNoBillingAccount: the customer has no billing account (or the command names no
	// customer): there is nowhere to book the payment.
	DeclineNoBillingAccount = "BillingAccountNotFound"
	// DeclineAccountNotActive: the customer's billing account is inactive (suspended) or closed.
	DeclineAccountNotActive = "BillingAccountNotActive"
	// DeclineSagaVoided: the saga was already voided (it timed out and its compensation reached
	// the service before the authorisation did), so nothing is captured.
	DeclineSagaVoided = "SagaVoided"
	// DeclineKeyReused: the saga id came again with another request.
	DeclineKeyReused = "IdempotencyKeyReused"
	// DeclineAboveThreshold and DeclineMethodDeclined are what the mock gateway gives.
	DeclineAboveThreshold = "AmountAboveThreshold"
	DeclineMethodDeclined = "PaymentMethodDeclined"
)

// Results of a void, reported in evt.payment.voided.
const (
	VoidResultVoided        = "voided"
	VoidResultAlreadyVoided = "already_voided"
	VoidResultNotAuthorized = "not_authorized"
)

// Decline reasons of a refund the mock gateway gives (a real provider's are mapped to a stable set).
const (
	// DeclineRefundExceedsCapture: the refunds of the capture would sum to more than it took.
	DeclineRefundExceedsCapture = "RefundExceedsCapture"
	// DeclineRefundVoided: the capture was voided, there is nothing to refund.
	DeclineRefundVoided = "CaptureVoided"
)

// Outcomes of CancelSagaPayment (the payment side of a cancelled order). The two refund outcomes
// are reported in evt.payment.refunded; the other two are VoidResultNotAuthorized (nothing was
// captured, the saga is remembered as voided so a late capture is declined) and
// VoidResultAlreadyVoided (the saga's compensation had given the money back), reported in
// evt.payment.voided.
const (
	CancelRefunded        = "refunded"
	CancelAlreadyRefunded = "already_refunded"
)

// CancelPaymentResult is the outcome of the payment side of a cancelled order. Payment is the
// refunded payment for CancelRefunded and CancelAlreadyRefunded, zero otherwise.
type CancelPaymentResult struct {
	Outcome string
	Payment Payment
}

// SagaPayment is the saga's request for a payment: a capture against the billing account of the
// customer, keyed by the saga id.
type SagaPayment struct {
	SagaID          string
	CustomerID      string
	Currency        string
	AmountMinor     int64 // zero is a free cart: authorised, nothing captured
	PaymentMethodID string
	Description     string
}

// SagaPaymentResult is the outcome of a SagaPayment: authorised with the provider's transaction
// id, or declined with a reason.
type SagaPaymentResult struct {
	Authorized    bool
	TransactionID string
	Reason        string
}

// FreeTransactionPrefix starts the transaction id of a free cart's authorisation, which has no
// payment behind it.
const FreeTransactionPrefix = "free-"

var zeroAmountPattern = regexp.MustCompile(`^0(?:\.0{1,2})?$`)

// ParseSagaAmount converts the text of the command's amount value to the minor unit. Unlike
// ParseAmount it admits zero (a free cart, 0). A negative, malformed or too precise value is
// domain.ErrInvalid.
func ParseSagaAmount(value string) (int64, error) {
	value = strings.TrimSpace(value)
	if zeroAmountPattern.MatchString(value) {
		return 0, nil
	}
	return ParseAmount(value)
}

// CleanSagaID refuses a saga id that cannot be an idempotency key (blank, over-long or not
// visible ASCII), domain.ErrInvalid.
func CleanSagaID(sagaID string) (string, error) {
	sagaID = strings.TrimSpace(sagaID)
	if sagaID == "" || len(sagaID) > maxID || !printable(sagaID) {
		return "", invalid("the sagaId must be 1-%d visible ASCII characters", maxID)
	}
	return sagaID, nil
}
