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
	RequestedBy      string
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
	RecordIntent(ctx context.Context, r ErasureRequest) (stored ErasureRequest, created bool, err error)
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
}
