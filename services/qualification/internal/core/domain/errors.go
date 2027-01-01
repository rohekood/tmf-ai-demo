package domain

import (
	"errors"
	"fmt"
)

type DomainError struct {
	Code    string
	Message string
	Err     error
}

func (e *DomainError) Error() string {
	if e.Err != nil {
		return fmt.Sprintf("[%s] %s: %v", e.Code, e.Message, e.Err)
	}
	return fmt.Sprintf("[%s] %s", e.Code, e.Message)
}

func (e *DomainError) Unwrap() error {
	return e.Err
}

// Predefined Domain Errors
var (
	ErrCodeInvalidInput     = "INVALID_INPUT"
	ErrCodeBackendFailure   = "BACKEND_FAILURE"
	ErrCodeResourceNotFound = "RESOURCE_NOT_FOUND"
)

func NewInvalidInputError(msg string, err error) error {
	return &DomainError{Code: ErrCodeInvalidInput, Message: msg, Err: err}
}

func NewBackendError(msg string, err error) error {
	return &DomainError{Code: ErrCodeBackendFailure, Message: msg, Err: err}
}

// ErrSessionConflict means a session ID is already stored with a different
// customer or address: the command reusing it is not a redelivery of the
// original, and retrying cannot fix it.
var ErrSessionConflict = errors.New("session id already used with a different customer or address")

// ErrSessionNotFound means no qualification session exists for the requested id.
var ErrSessionNotFound = errors.New("session not found")

// ErrSessionExpired means the qualification session exists but is past its expiry.
var ErrSessionExpired = errors.New("session expired")

// ErrCustomerErased means the command names a customer whose data was erased
// (docs/architecture/PERSONAL_DATA.md s.4.5): nothing of it is stored, and retrying cannot help.
var ErrCustomerErased = errors.New("customer erased")
