package domain

import "errors"

var (
	ErrNotFound          = errors.New("record not found")
	ErrAlreadyExists     = errors.New("record already exists")
	ErrInvalidInput      = errors.New("invalid input")
	ErrInternal          = errors.New("internal error")
	ErrSpecificationUsed = errors.New("specification is in use")
)

// ValidationError is an ErrInvalidInput that carries a caller-safe, field-level
// detail authored by the domain (never wrapped infrastructure text). errors.Is
// matches ErrInvalidInput, so existing sentinel checks keep working.
type ValidationError struct {
	Detail string
}

// NewValidationError returns an ErrInvalidInput carrying detail, e.g. "name is required".
func NewValidationError(detail string) error {
	return &ValidationError{Detail: detail}
}

func (e *ValidationError) Error() string { return ErrInvalidInput.Error() + ": " + e.Detail }

// Is reports whether target is the ErrInvalidInput sentinel.
func (e *ValidationError) Is(target error) bool { return target == ErrInvalidInput }
