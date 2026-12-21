package handler

import (
	"context"
	"errors"

	"tmf/pkg/rabbitmq"
	"tmf/services/product-catalog-management/internal/core/domain"
)

// Machine-readable error codes carried in the "code" field of RPC error replies.
// The "error" field stays a human-readable message (backward compatible).
const (
	CodeInvalidInput  = "INVALID_INPUT"
	CodeNotFound      = "NOT_FOUND"
	CodeAlreadyExists = "ALREADY_EXISTS"
	CodeConflict      = "CONFLICT"
	CodeInternal      = "INTERNAL"
)

// genericInternalMessage is the only text callers see for unexpected failures.
const genericInternalMessage = "internal error"

// classifyError maps an error to its code and a caller-safe message.
//
// Known domain errors keep their own message: the sentinel's text, never any
// wrapped infrastructure detail; a domain.ValidationError also shows its
// field-level detail. Everything else is INTERNAL with a generic message.
func classifyError(err error) (code, message string) {
	// Domain-authored validation detail is safe to show (field-level text only).
	var ve *domain.ValidationError
	if errors.As(err, &ve) {
		return CodeInvalidInput, ve.Error()
	}
	for _, m := range []struct {
		target error
		code   string
	}{
		{domain.ErrInvalidInput, CodeInvalidInput},
		{domain.ErrNotFound, CodeNotFound},
		{domain.ErrAlreadyExists, CodeAlreadyExists},
		{domain.ErrSpecificationUsed, CodeConflict},
	} {
		if errors.Is(err, m.target) {
			return m.code, m.target.Error()
		}
	}
	return CodeInternal, genericInternalMessage
}

// errorReply builds the error envelope {"error": <safe message>, "code": <code>}.
func errorReply(err error) map[string]string {
	code, message := classifyError(err)
	return map[string]string{"error": message, "code": code}
}

// correlationIDFrom returns the AMQP correlation id of the request, if any.
func correlationIDFrom(ctx context.Context) string {
	id, _ := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID).(string)
	return id
}
