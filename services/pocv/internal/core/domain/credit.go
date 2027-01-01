package domain

import "errors"

// ErrCreditCurrencyUnsupported is Credit Check's answer (envelope code unsupported_currency) for a
// currency it has no thresholds for: a policy refusal, not a missing decision to retry.
var ErrCreditCurrencyUnsupported = errors.New("credit check does not support this currency")

// Credit check, as the quote handover uses it (cmd.credit.check.assess,
// services/credit-check/docs/ARCHITECTURE.md s.2). The decision values are Credit Check's.
const (
	CreditApproved = "approved"
	CreditDeclined = "declined"
	CreditReferred = "referred"

	// CreditCurrency is the currency of a quote that carries none. Every other currency is sent
	// to Credit Check as the quote has it: Credit Check owns which currencies it can score.
	CreditCurrency = "EUR"
)

// CreditRequest is what the handover knows of the customer and the order. The credit facts
// (tenure, defaults, arrears) are not sent: Credit Check reads the customer's history from its own
// store by CustomerID, so the handover is scored on the real record.
type CreditRequest struct {
	CustomerID    string
	MonthlyAmount float64
	Currency      string
	CartID        string
	OrderID       string
}

// CreditAssessment is Credit Check's decision with its reason codes.
type CreditAssessment struct {
	Decision string
	Reasons  []string
}

// Reasons a quote handover ends in a FAILED saga without an order, recorded on the saga.
const (
	QuoteRejectedCreditDeclined     = "CREDIT_DECLINED"
	QuoteRejectedCreditCurrency     = "CREDIT_CURRENCY_UNSUPPORTED"
	QuoteRejectedCartMismatch       = "CART_SAGA_MISMATCH"
	QuoteRejectedCartAlreadyOrdered = "CART_ALREADY_ORDERED"
)

// CreditReviewRejected is the reason of a saga that ended FAILED because the operator rejected the
// held order of a referred checkout (status event reason and history entry).
const CreditReviewRejected = "CREDIT_REVIEW_REJECTED"

// CreditReviewConflict is the reason of a saga that ended FAILED because Order Management answered
// its review with a conflict: the order is no longer held (cancelled meanwhile, or already decided),
// so no review can ever resume the saga.
const CreditReviewConflict = "CREDIT_REVIEW_CONFLICT"

// CreditReviewExpired is the reason of a saga that ended FAILED because nobody reviewed the held
// order in time: the saga monitor rejected it with ReviewExpiredReason (docs/design/04_order_capture_saga.md s.7).
const CreditReviewExpired = "CREDIT_REVIEW_EXPIRED"

// ReviewExpiredReason is the reason the saga monitor sends with the automatic rejection
// (cmd.order.management.review, decision rejected). Order Management echoes it in
// evt.order.management.reviewed. The reason alone does not make an answer the monitor's: an
// operator may type the same free text, so POCV also requires the saga's history mark
// HistoryCreditReviewExpiryRequested (only the monitor writes it).
const ReviewExpiredReason = "review expired"

// ExpiryReason is the reason of one expiry request: ReviewExpiredReason plus the random ref the
// monitor stored in its history mark. POCV classifies an answer as the monitor's expiry only when
// the reason equals ExpiryReason(ref) of the mark, so an operator's free text, even the bare
// ReviewExpiredReason, is never taken for it: that is the distinction between an operator's
// rejection and a system expiry (TMF622 state-change reasons). An empty ref (a mark written
// before refs existed) gives the bare ReviewExpiredReason.
func ExpiryReason(ref string) string {
	if ref == "" {
		return ReviewExpiredReason
	}
	return ReviewExpiredReason + " (ref " + ref + ")"
}

// History entries the saga monitor writes for a HELD saga (the review SLA). The "credit-review-held" entry of the
// hold itself carries the time the SLA counts from.
const (
	HistoryCreditReviewHeld     = "credit-review-held"
	HistoryCreditReviewReminded = "credit-review-reminded"
	// HistoryCreditReviewExpiryRequested is written in the transaction that queues the automatic
	// rejection, so the rejection is queued once however many monitors run.
	HistoryCreditReviewExpiryRequested = "credit-review-expiry-requested"
	// HistoryCreditReviewExpiryResent marks a re-send of the expiry command that Order Management
	// did not answer; HistoryCreditReviewExpiryStuck marks the one alert after the re-sends ran out.
	HistoryCreditReviewExpiryResent = "credit-review-expiry-resent"
	HistoryCreditReviewExpiryStuck  = "credit-review-expiry-stuck"
)

// OperatorReminderLogMessage is the message of the WARN log record POCV writes once when a held
// order has waited past the reminder threshold (attributes sagaId, orderId, customerId, reasons,
// heldSince, expiresAt). An alert or a log search matches this exact message.
const OperatorReminderLogMessage = "Credit referral: order held, review overdue"

// OperatorExpiryLogMessage is the message of the WARN log record POCV writes once when it
// rejects a held order that nobody reviewed in time (same attributes as the reminder).
const OperatorExpiryLogMessage = "Credit referral: review expired, rejecting the held order"

// OperatorExpiryResentLogMessage is the message of the WARN log record written each time the
// expiry command is sent again because a saga is still HELD without Order Management's answer.
const OperatorExpiryResentLogMessage = "Credit referral: no answer to the expiry rejection, sending it again"

// OperatorExpiryStuckLogMessage is the message of the ERROR log record written once when the
// re-sends got no answer either: the saga stays HELD and needs the manual recovery of
// docs/design/04_order_capture_saga.md s.7. An alert matches this exact message.
const OperatorExpiryStuckLogMessage = "Credit referral: expiry rejection unanswered, saga stuck HELD"

// OperatorReviewLogMessage is the message of the WARN log record POCV writes when an order is held
// for the operator's credit review (attributes sagaId, orderId, customerId, reasons). It is the
// operator notification: an alert or a log search matches this exact message
// (docs/design/04_order_capture_saga.md s.7).
const OperatorReviewLogMessage = "Credit referral: order held, operator review needed"

// Outcomes of a quote handover (see QuoteHandover).
const (
	QuoteHandoverStarted   = "started"         // a new saga was started for the quote
	QuoteHandoverFolded    = "folded"          // the quote became an alias of the cart's running saga
	QuoteHandoverRejected  = "rejected"        // no order: a FAILED saga records Reason
	QuoteHandoverDuplicate = "already_handled" // a redelivery: the quote's saga already exists
)

// QuoteHandover is what StartSagaFromQuote did with an accepted quote.
type QuoteHandover struct {
	Outcome string
	// Reason is the QuoteRejected* code, set only for QuoteHandoverRejected.
	Reason string
}

// FailureInventoryUnavailable is the reason of a saga that ended FAILED because the inventory
// provider could not reserve the ordered resource (history entry and status event reason).
const FailureInventoryUnavailable = "INVENTORY_UNAVAILABLE"

// FailurePaymentFailed is the reason of a saga that ended FAILED because its payment was declined. It
// is a stable code only: why a payment was declined stays in the provider's reply and logs, never in
// what the customer is shown.
const FailurePaymentFailed = "PAYMENT_FAILED"

// FailurePaymentNotAttempted is the reason of a saga that ended FAILED because the cart total could
// not be charged (missing, negative, or still being priced) or the checkout carried no usable
// payment method token (then with a declineReason below), so no payment was sent. Nothing about
// the cart's internals is exposed with it.
const FailurePaymentNotAttempted = "PAYMENT_NOT_ATTEMPTED"

// The declineReason of a PAYMENT_NOT_ATTEMPTED saga whose payment method token was unusable: no
// token for a cart with something to pay (a checkout that skipped the BFF's check, a quote handover),
// or one that is not a provider token's shape. The token is never named in the reason.
const (
	DeclinePaymentMethodMissing = "PaymentMethodMissing"
	DeclinePaymentMethodInvalid = "PaymentMethodInvalid"
)
