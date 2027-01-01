package domain

import (
	"context"
	"errors"
	"time"
)

// ErasureState is the state of an erasure request in the completion ledger
// (docs/architecture/PERSONAL_DATA.md 4.10). The values equal tmf/pkg/erasure's State.
type ErasureState string

const (
	ErasureCommitted ErasureState = "committed" // intent recorded; journal entry and delete are retried
	ErasureDeleted   ErasureState = "deleted"   // the delete transaction committed
	ErasureCompleted ErasureState = "completed" // every expected service confirmed
	ErasureVoided    ErasureState = "voided"    // cancelled before the delete
)

// The kinds of requester an erasure request records (erasure_requests.requested_by). The ledger never
// holds the acting user's identifier: for a self-service erasure that identifier is the data subject's
// own, and the ledger is kept, restored from backups and copied into the audit log.
const (
	RequesterSelf   = "self"   // the acting user is the customer being erased
	RequesterStaff  = "staff"  // any other authenticated user (a staff member acting for the customer)
	RequesterSystem = "system" // a service: a party deletion event, the retry worker, the replay
)

// ErrErasureRefused marks a refusal that will not go away (the customer was found not eligible, or no
// longer exists): the request is voided, not retried.
var ErrErasureRefused = errors.New("erasure refused")

// ErasureConfirmation is what one service reported for a request (evt.privacy.customer.erased).
type ErasureConfirmation struct {
	Outcome    string    `json:"outcome"`
	ErasedAt   time.Time `json:"erasedAt"`
	ReceivedAt time.Time `json:"receivedAt"`
}

// ErasureRequest is one row of the completion ledger. It never holds the clear customer id: CustomerRef
// is its HMAC and IDEncrypted the id sealed under the ledger key.
type ErasureRequest struct {
	RequestID        string
	CustomerRef      string
	IDEncrypted      string
	KeyVersion       string
	State            ErasureState
	RequestedBy      string // one of the Requester* kinds, never an identifier
	RequestedAt      time.Time
	DeletedAt        *time.Time
	CompletedAt      *time.Time
	VoidedAt         *time.Time
	VoidReason       string
	VoidedBy         string
	VoidApprovedBy   string
	ExpectedServices []string
	Confirmations    map[string]ErasureConfirmation
	Attempts         int
	LastAttemptAt    *time.Time
	LastError        string
}

// MissingServices lists the expected services that have not confirmed yet.
func (r ErasureRequest) MissingServices() []string {
	var missing []string
	for _, s := range r.ExpectedServices {
		if _, ok := r.Confirmations[s]; !ok {
			missing = append(missing, s)
		}
	}
	return missing
}

// ErasureStore is the persistence of the completion ledger and of the erase itself. Writes need the
// transaction of the context (TransactionManager.RunInTransaction).
type ErasureStore interface {
	// RecordIntent inserts the request in state committed unless the customer already has an open
	// request, which it returns instead (created is false).
	// Only a request still in state committed is reused: a deleted one belongs to a customer that is
	// gone, so a customer that exists again (same id) gets a new request.
	RecordIntent(ctx context.Context, r ErasureRequest) (stored ErasureRequest, created bool, err error)
	// FindErased returns the latest request of the customer_ref whose delete committed (state deleted
	// or completed), or ErrNotFound: a redelivered delete command answers from it.
	FindErased(ctx context.Context, customerRef string) (*ErasureRequest, error)
	Get(ctx context.Context, requestID string) (*ErasureRequest, error)
	// Runnable returns the requests still in state committed, oldest first.
	Runnable(ctx context.Context, limit int) ([]ErasureRequest, error)
	RecordAttempt(ctx context.Context, requestID string, cause error) error
	// AddConfirmation stores one service's confirmation on the customer's latest request and completes
	// the request when every expected service has confirmed. found is false when the ledger has no
	// request for the customer_ref.
	AddConfirmation(ctx context.Context, customerRef, service string, c ErasureConfirmation) (found, completed bool, err error)
	RecordVoid(ctx context.Context, requestID, reason, voidedBy, approvedBy string) error
	// Restore (re)creates the request as a deleted one with no confirmation, for the replay after a
	// restore, and returns the id of the row it wrote (an open request of the same customer under
	// another id is reused).
	Restore(ctx context.Context, r ErasureRequest) (requestID string, err error)
	// Counts returns the requests not completed or voided, and those of them older than overdueAfter.
	Counts(ctx context.Context, overdueAfter time.Duration) (pending, overdue int, err error)
	// CustomerIDs pages through the customer ids (for the replay's customer_ref fallback).
	CustomerIDs(ctx context.Context, after string, limit int) ([]string, error)
	// RedactAudit redacts the customer's audit.logged_actions rows, ScrubOutbox the payloads of its
	// own outbox rows (PERSONAL_DATA.md 4.8 and 4.9). Both run in the erase transaction.
	RedactAudit(ctx context.Context, customerID, tombstoneID string) (int64, error)
	ScrubOutbox(ctx context.Context, customerID string, retention time.Duration) (int64, error)
	// StripOutboxIdentity removes the acting user's headers (user, X-User-ID) from every outbox row
	// that names the customer, the evt.customer.deleted row included: the headers of a self-service
	// change carry the data subject's own identifier. Run it before ScrubOutbox, which replaces the
	// payload the rows are found by.
	StripOutboxIdentity(ctx context.Context, customerID string) (int64, error)
	// LockParty takes a transaction-scoped lock on the party id: two erasures of customers of one
	// person queue on it, so the one that commits last counts the customers left of the person after
	// the other's delete committed, and exactly one of them finds none. It is released at commit or
	// rollback and needs the transaction of the context.
	LockParty(ctx context.Context, partyID string) error
	// LockCustomer takes a transaction-scoped lock on the customer_ref: the recording of an intent and
	// the delete transaction of one customer queue on it, so an intent is never recorded for a customer
	// whose delete commits in between (an extra request, voided because the customer is gone). It is
	// released at commit or rollback and needs the transaction of the context.
	LockCustomer(ctx context.Context, customerRef string) error
	// PruneLedger deletes the requests that ended (completed or voided) before the cutoff, and returns
	// how many. A request that is committed or deleted is never deleted, however old: it is pending.
	PruneLedger(ctx context.Context, cutoff time.Time) (int64, error)
}
