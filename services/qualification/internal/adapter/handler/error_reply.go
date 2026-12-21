package handler

import (
	"errors"

	"tmf/services/qualification/internal/core/domain"
)

// Machine-readable codes carried in the "code" field of RPC error replies; the
// BFF maps them to HTTP statuses.
const (
	CodeNotFound = "NOT_FOUND"
	CodeInternal = "INTERNAL"
)

// genericInternalMessage is the only text callers see for unexpected failures.
const genericInternalMessage = "internal error"

// classifyError maps an error to its code and a caller-safe message: known
// domain errors keep their sentinel text, everything else is INTERNAL.
func classifyError(err error) (code, message string) {
	switch {
	case errors.Is(err, domain.ErrSessionNotFound):
		return CodeNotFound, domain.ErrSessionNotFound.Error()
	case errors.Is(err, domain.ErrSessionExpired):
		return CodeNotFound, domain.ErrSessionExpired.Error()
	default:
		return CodeInternal, genericInternalMessage
	}
}
