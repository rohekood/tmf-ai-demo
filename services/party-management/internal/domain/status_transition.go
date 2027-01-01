package domain

import (
	"errors"
	"fmt"
	"strings"
)

var (
	// ErrInvalidStatus is the answer to an update or patch whose status is not a status of the party's
	// type. It is an input error (INVALID_INPUT, 422 at the BFF).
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

// statusesFor lists the statuses a party of type t may be given: the TMF632 values (individual:
// initialized, validated, deceased; organization: initialized, validated, closed) plus the project
// extensions Active, DeletionPending and Deleted. The TMF spelling is lower case; the stored one is the
// capitalised form below.
func statusesFor(t PartyType) []PartyStatus {
	final := PartyStatusDeceased
	if t == PartyTypeOrganization {
		final = PartyStatusClosed
	}
	return []PartyStatus{PartyStatusInitialized, PartyStatusValidated, final, PartyStatusActive, PartyStatusDeletionPending, PartyStatusDeleted}
}

// CheckStatusTransition decides whether an update or patch may move a party of type t from status from
// to status to, and returns the status to store. An empty status keeps from. The status is matched
// case-insensitively (TMF632 spells it in lower case) and is returned in the stored, capitalised form.
// An unchanged status is always allowed (the other fields of a DeletionPending party may still be
// patched). Otherwise to must be a status of the party type (ErrInvalidStatus: deceased is for
// individuals only, closed for organizations only), and neither side may be DeletionPending or Deleted
// (ErrStatusTransition): only the erasure commands move a party into or out of those. Deceased and
// Closed are not terminal: TMF632 names the values but defines no transitions.
func CheckStatusTransition(t PartyType, from, to string) (string, error) {
	if to == "" || to == from {
		return from, nil
	}
	var next PartyStatus
	for _, s := range statusesFor(t) {
		if strings.EqualFold(to, string(s)) {
			next = s
		}
	}
	if next == "" {
		return "", fmt.Errorf("%w: %q", ErrInvalidStatus, to)
	}
	if string(next) == from {
		return from, nil
	}
	if isErasureStatus(next) || isErasureStatus(PartyStatus(from)) {
		return "", fmt.Errorf("%w: %s to %s", ErrStatusTransition, from, next)
	}
	return string(next), nil
}

// CanonicalStatus returns the stored, capitalised spelling of s (matched case-insensitively against
// every status of either party type), or s as sent when it is not a known status. The search filter
// uses it so `?status=deceased` finds the stored `Deceased` while the SQL stays an exact match on
// parties.status (an index on status remains usable); an unknown value simply matches nothing.
func CanonicalStatus(s string) string {
	for _, t := range []PartyType{PartyTypeIndividual, PartyTypeOrganization} {
		for _, known := range statusesFor(t) {
			if strings.EqualFold(s, string(known)) {
				return string(known)
			}
		}
	}
	return s
}
