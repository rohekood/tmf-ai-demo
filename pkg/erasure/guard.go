package erasure

import (
	"context"
	"errors"
	"fmt"
)

// State is the state of a request in the service's erasure_requests table (PERSONAL_DATA.md 4.10).
type State string

// The states of a request. committed is the state a request is created in, after the intent
// transaction; deleted is set by the transaction that deletes the customer; completed when every
// expected service confirmed; voided when the request was cancelled before any delete.
const (
	StateCommitted State = "committed"
	StateDeleted   State = "deleted"
	StateCompleted State = "completed"
	StateVoided    State = "voided"
)

// The refusals of the guard.
var (
	// ErrRequestVoided: the request was voided; the retry does nothing and acknowledges.
	ErrRequestVoided = errors.New("erasure request is voided")
	// ErrAlreadyDeleted: the delete transaction already committed; the retry skips the delete.
	ErrAlreadyDeleted = errors.New("erasure request is already deleted")
	// ErrDeleteCommitted: a void is refused once the delete has committed. A late void would make
	// replay skip a customer that was erased and later restored.
	ErrDeleteCommitted = errors.New("erasure void refused: the delete has already committed")
	// ErrUnknownState: the stored state is none of the four.
	ErrUnknownState = errors.New("erasure request is in an unknown state")
)

// MayDelete is nil only for a committed request.
func MayDelete(s State) error {
	switch s {
	case StateCommitted:
		return nil
	case StateVoided:
		return ErrRequestVoided
	case StateDeleted, StateCompleted:
		return ErrAlreadyDeleted
	}
	return fmt.Errorf("%w: %q", ErrUnknownState, string(s))
}

// MayVoid is nil only for a committed request. A voided request is refused as well: the void is
// immutable and a second one is not needed.
func MayVoid(s State) error {
	switch s {
	case StateCommitted:
		return nil
	case StateDeleted, StateCompleted:
		return ErrDeleteCommitted
	case StateVoided:
		return ErrRequestVoided
	}
	return fmt.Errorf("%w: %q", ErrUnknownState, string(s))
}

// StateTx is the service's erasure_requests row access inside one database transaction.
type StateTx interface {
	// LockState re-reads the state of the request and holds its row lock until the transaction
	// ends (SELECT state FROM erasure_requests WHERE request_id = $1 FOR UPDATE).
	LockState(ctx context.Context, requestID string) (State, error)
	// SetState writes the new state.
	SetState(ctx context.Context, requestID string, s State) error
}

// TxRunner runs fn in one database transaction: commit when fn returns nil, rollback otherwise.
type TxRunner interface {
	InTx(ctx context.Context, fn func(ctx context.Context, tx StateTx) error) error
}

// GuardedDelete is the durable retry's delete step. In one transaction it re-reads the request state
// under its row lock, refuses unless it is committed (ErrRequestVoided, ErrAlreadyDeleted: the caller
// does nothing and moves on), runs del, a closure that performs the service's delete work on the
// same transaction, and marks the request deleted, so the delete and the state change commit
// together. Because the void takes the same row lock, a void and a delete of one request are
// serialised: one of them wins and the other sees its result.
func GuardedDelete(ctx context.Context, r TxRunner, requestID string, del func(ctx context.Context) error) error {
	return r.InTx(ctx, func(ctx context.Context, tx StateTx) error {
		s, err := tx.LockState(ctx, requestID)
		if err != nil {
			return err
		}
		if err := MayDelete(s); err != nil {
			return err
		}
		if err := del(ctx); err != nil {
			return err
		}
		return tx.SetState(ctx, requestID, StateDeleted)
	})
}

// GuardedVoid cancels a request: in one transaction it re-reads the state under the row lock,
// refuses unless it is committed (ErrDeleteCommitted once the delete has committed), runs appendVoid,
// which appends the signed void entry (Writer.AppendVoid), and marks the request voided. When the
// append fails the transaction rolls back and the request stays committed; the void command can be
// retried, the append being idempotent. Residual window: if the commit itself fails after a
// successful append, a void entry exists while the state is still committed; the operator retries
// the void (idempotent), and until then the retry must not be run for that request.
func GuardedVoid(ctx context.Context, r TxRunner, requestID string, appendVoid func(ctx context.Context) error) error {
	return r.InTx(ctx, func(ctx context.Context, tx StateTx) error {
		s, err := tx.LockState(ctx, requestID)
		if err != nil {
			return err
		}
		if err := MayVoid(s); err != nil {
			return err
		}
		if err := appendVoid(ctx); err != nil {
			return err
		}
		return tx.SetState(ctx, requestID, StateVoided)
	})
}
