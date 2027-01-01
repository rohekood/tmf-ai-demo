package domain

import (
	"errors"
	"time"
)

// Collection is the charge of one issued bill through Account Payment: a state machine with one row
// per bill, so a bill is charged once however many replicas, redeliveries and restarts there are
// (the row is the bill's own; the idempotency key sent to Account Payment is derived from the bill
// id too, which is what protects the moment between asking and recording the answer).
type Collection struct {
	BillID           string
	BillingAccountID string
	State            string
	// Amount is what the first attempt asked for, in cents of Currency; zero until the first
	// attempt starts. Every later attempt asks for exactly this.
	Amount   int64
	Currency string
	// Attempts counts the claims of the row (a retry after a transient failure or a lost lease is
	// another attempt).
	Attempts int
	// PaymentID is Account Payment's payment, once it captured the money.
	PaymentID string
	// FailureReason says why the collection failed (State failed) or was skipped (State skipped: a
	// consent refusal or predatesCollection), a code: the gateway's decline
	// reason or one of the Collect* reasons below. LastError is the last transient error, for the
	// operator's logs; it is never returned by the API.
	FailureReason string
	LastError     string
	NextAttemptAt time.Time
	UpdatedAt     time.Time
}

// Collection states.
const (
	CollectionPending    = "pending"
	CollectionCollecting = "collecting"
	CollectionCharged    = "charged"
	CollectionCollected  = "collected"
	CollectionFailed     = "failed"
	CollectionNotDue     = "notDue"
	CollectionSkipped    = "skipped"
)

// Failure reasons of a collection that are not the gateway's own decline reason.
const (
	// CollectNoPaymentMethod: the customer has nothing on file to charge (no payment was ever captured).
	CollectNoPaymentMethod = "noPaymentMethod"
	// CollectNoBillingAccount: Account Payment has no billing account of the customer.
	CollectNoBillingAccount = "unknownAccount"
	// CollectAccountNotActive: the customer is suspended or closed.
	CollectAccountNotActive = "accountNotActive"
	// CollectRejected: Account Payment refused the request itself (a bug or a changed contract, not
	// the customer's money); an operator must look.
	CollectRejected = "collectionRejected"
	// CollectUnavailable: Account Payment or the gateway could not be reached on every attempt.
	CollectUnavailable = "collectionUnavailable"
	// CollectDeclined is the reason when Account Payment declined without saying why.
	CollectDeclined = "declined"
	// CollectNoConsent: the customer never agreed to recurring charges with the payment method on file.
	// Like the next two it is the reason of a skipped collection, not a failure: nothing was charged
	// and nothing will be, until the customer has agreed.
	CollectNoConsent = "noConsent"
	// CollectConsentWithdrawn: the customer agreed and has withdrawn the agreement.
	CollectConsentWithdrawn = "consentWithdrawn"
	// CollectConsentAfterBill: the customer agreed only after this bill was issued; a bill issued
	// before the agreement is never charged automatically.
	CollectConsentAfterBill = "consentAfterBill"
	// CollectPredates marks a bill made before collection existed (never charged retroactively).
	CollectPredates = "predatesCollection"
)

// NewCollection is the collection a bill is born with: pending, due when the bill was issued.
func NewCollection(b Bill) Collection {
	return Collection{BillID: b.ID, BillingAccountID: b.BillingAccountID, State: CollectionPending, NextAttemptAt: b.BillDate, UpdatedAt: b.BillDate}
}

// Terminal reports whether the collection can no longer change.
func (c Collection) Terminal() bool {
	switch c.State {
	case CollectionCollected, CollectionFailed, CollectionNotDue, CollectionSkipped:
		return true
	}
	return false
}

// MaxCollectionAttempts is how many times a bill's charge is attempted before the failure is
// recorded as CollectUnavailable (a charge that could not be reached on any of them).
const MaxCollectionAttempts = 8

// Retry backoff: the wait after the n-th failed attempt doubles from CollectionBackoffBase up to
// CollectionBackoffMax.
const (
	CollectionBackoffBase = 30 * time.Second
	CollectionBackoffMax  = time.Hour
)

// CollectionBackoff is how long to wait after the attempt-th failed attempt (1 is the first).
func CollectionBackoff(attempt int) time.Duration {
	d := CollectionBackoffBase
	for i := 1; i < attempt && d < CollectionBackoffMax; i++ {
		d *= 2
	}
	return min(d, CollectionBackoffMax)
}

// CollectionUpdate is the move of a claimed collection: State is where it goes and the other fields
// what is recorded with it (zero values leave the column as it is, but for NextAttemptAt, which a
// move back to pending sets).
type CollectionUpdate struct {
	State         string
	Amount        int64
	Currency      string
	PaymentID     string
	FailureReason string
	LastError     string
	NextAttemptAt time.Time
}

// ErrCollectionUnavailable marks a charge that could not be tried or answered for a reason that may
// pass: Account Payment unreachable, a gateway error, a token that could not be had. The collection
// is retried with a backoff.
var ErrCollectionUnavailable = errors.New("bill collection unavailable")

// CollectionCharge is what Account Payment is asked to charge: the bill, to the customer's account.
type CollectionCharge struct {
	// CustomerID is the billing account id (the customer id) of the bill.
	CustomerID string
	BillID     string
	Currency   string
	// Amount is in cents.
	Amount int64
	// BillIssuedAt is when the bill was issued: Account Payment charges it only under a consent that
	// was given at least a clock-skew margin (10 s) before it.
	BillIssuedAt time.Time
}

// CollectionResult is Account Payment's definite answer to a charge: the money was captured
// (Paid, with the payment) or it was refused (Reason says why: the gateway's decline reason or a
// Collect* code). Anything that is not definite is an error wrapping ErrCollectionUnavailable.
//
// NotCharged is a refusal that is no failure: Account Payment did not ask the gateway because the
// customer has no standing consent to recurring charges that predates the bill (Reason is one of
// CollectNoConsent, CollectConsentWithdrawn, CollectConsentAfterBill). The collection is recorded
// as skipped: visible on the bill, never retried, never charged.
type CollectionResult struct {
	Paid       bool
	NotCharged bool
	PaymentID  string
	Reason     string
}

// CollectionKey is the idempotency key under which Account Payment stores the payment of a bill's
// collection (the payment's correlator): the same derivation as Account Payment's BillKeyFor.
func CollectionKey(billID string) string { return "bill-" + billID }

// CollectionPayment finds the payment Account Payment holds for the bill's collection key among the
// account's payments, if the collection was asked before.
func CollectionPayment(payments []Payment, billID string) (Payment, bool) {
	for _, p := range payments {
		if p.CorrelatorID == CollectionKey(billID) {
			return p, true
		}
	}
	return Payment{}, false
}
