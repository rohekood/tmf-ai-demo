package domain

import (
	"errors"
	"fmt"
)

var (
	// ErrInvalidStatus is the answer to an update or patch whose status is not one of the party
	// statuses. It is an input error (INVALID_INPUT, 422 at the BFF).
	ErrInvalidStatus = errors.New("invalid party status")
	// ErrStatusTransition is the answer to an update or patch that would move the party between the
	// ordinary statuses and the erasure statuses (DeletionPending, Deleted). Those are entered only by
	// cmd.party.delete and left only by cmd.party.finalize_deletion and cmd.party.cancel_deletion. It
	// conflicts with the state of the party (CONFLICT, 409 at the BFF).
	ErrStatusTransition = errors.New("party status transition not allowed")
)

// isErasureStatus reports whether s belongs to the deletion saga.
func isErasureStatus(s PartyStatus) bool {
	return s == PartyStatusDeletionPending || s == PartyStatusDeleted
}

// CheckStatusTransition decides whether an update or patch may move a party from status from to
// status to. An empty or unchanged status is always allowed (the other fields of a DeletionPending
// party may still be patched). Otherwise to must be a known status (ErrInvalidStatus), and neither
// side may be DeletionPending or Deleted (ErrStatusTransition): only the erasure commands move a
// party into or out of those.
func CheckStatusTransition(from, to string) error {
	if to == "" || to == from {
		return nil
	}
	switch PartyStatus(to) {
	case PartyStatusInitialized, PartyStatusValidated, PartyStatusActive, PartyStatusDeletionPending, PartyStatusDeleted:
	default:
		return fmt.Errorf("%w: %q", ErrInvalidStatus, to)
	}
	if isErasureStatus(PartyStatus(to)) || isErasureStatus(PartyStatus(from)) {
		return fmt.Errorf("%w: %s to %s", ErrStatusTransition, from, to)
	}
	return nil
}
