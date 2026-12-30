package domain

import "errors"

// Domain-specific errors for Customer management
var (
	// ErrNotFound indicates that a requested customer was not found
	ErrNotFound = errors.New("customer not found")

	// ErrInvalidType indicates an invalid type was provided
	ErrInvalidType = errors.New("invalid type")

	// ErrInvalidPayload indicates the request payload is malformed or missing required fields
	ErrInvalidPayload = errors.New("invalid payload")

	// ErrIDRequired indicates the ID is required but was not provided
	ErrIDRequired = errors.New("id is required")

	// ErrPartyNotFound indicates the party referenced by an onboarding does not exist
	ErrPartyNotFound = errors.New("the party was not found")

	// ErrPartyDeleted indicates the referenced party has been deleted
	ErrPartyDeleted = errors.New("the party has been deleted and cannot be used for onboarding")

	// ErrPartyDeletionPending indicates the referenced party is pending deletion
	ErrPartyDeletionPending = errors.New("the party is pending deletion and cannot be used for onboarding")

	// ErrInvalidReferredType indicates an engagedParty @referredType that is neither Individual nor Organization
	ErrInvalidReferredType = errors.New("engagedParty @referredType must be Individual or Organization")

	// ErrPartyTypeMismatch indicates an engagedParty @referredType that differs from the type of the party it points to
	ErrPartyTypeMismatch = errors.New("engagedParty @referredType does not match the type of the party")
)
