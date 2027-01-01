package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"tmf/services/party-management/internal/domain"
)

// Machine-readable codes carried in the "code" field of RPC error replies. They
// match the codes the BFF maps to HTTP statuses (replyStatus).
const (
	CodeInvalidInput  = "INVALID_INPUT"
	CodeNotFound      = "NOT_FOUND"
	CodeAlreadyExists = "ALREADY_EXISTS"
	CodeConflict      = "CONFLICT"
	CodeInternal      = "INTERNAL"
)

// Caller-safe messages. Nothing reaches an RPC caller except these and the
// sentinel texts of the domain errors.
const (
	msgAlreadyExists  = "a party with these details already exists"
	msgReferenced     = "the party is still referenced by other records"
	msgInvalidPayload = "invalid payload"
	msgInternal       = "internal error"
	// msgCustomerCheck answers a delete whose customer pre-check could not be completed: the
	// delete is refused (fail closed), nothing was changed, and a retry is safe.
	msgCustomerCheck = "could not verify that the party has no linked customers; the party was not deleted, try again later"
)

// errMissingAuthorization is returned by JWTMiddleware; it carries no code.
var errMissingAuthorization = errors.New("missing Authorization header")

// errCustomerCheckFailed wraps a failed delete pre-check (customer-management unreachable, timing
// out, rejecting the query or sending an unparsable reply). It is an INTERNAL (transient) error
// with its own caller-safe message, so the BFF answers 502 as for any failed upstream.
var errCustomerCheckFailed = errors.New("customer pre-check failed")

// pgUniqueViolation is the PostgreSQL SQLSTATE for a unique constraint violation.
const (
	pgUniqueViolation     = "23505"
	pgForeignKeyViolation = "23503"
)

// isDuplicateKey reports whether err is a unique or primary key violation.
func isDuplicateKey(err error) bool {
	var pgErr *pgconn.PgError
	return errors.Is(err, gorm.ErrDuplicatedKey) || errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation
}

// classifyError maps an error to its code and a caller-safe message. Known
// domain errors keep their sentinel text (never wrapped detail), a unique
// violation becomes ALREADY_EXISTS without the constraint name, malformed JSON
// is an invalid payload, and everything else is INTERNAL with a generic message.
func classifyError(err error) (code, message string) {
	var pgErr *pgconn.PgError
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return CodeNotFound, domain.ErrNotFound.Error()
	case errors.Is(err, domain.ErrInvalidType):
		return CodeInvalidInput, domain.ErrInvalidType.Error()
	case errors.Is(err, domain.ErrIDRequired):
		return CodeInvalidInput, domain.ErrIDRequired.Error()
	case errors.Is(err, domain.ErrInvalidAttachmentURL):
		return CodeInvalidInput, domain.ErrInvalidAttachmentURL.Error()
	case errors.Is(err, domain.ErrInvalidAttachmentRef):
		return CodeInvalidInput, domain.ErrInvalidAttachmentRef.Error()
	case errors.Is(err, domain.ErrAttachmentSourceRequired):
		return CodeInvalidInput, domain.ErrAttachmentSourceRequired.Error()
	case errors.Is(err, domain.ErrAttachmentURLOnStored):
		return CodeInvalidInput, domain.ErrAttachmentURLOnStored.Error()
	case errors.Is(err, domain.ErrPartyErased):
		return CodeConflict, domain.ErrPartyErased.Error()
	case errors.Is(err, domain.ErrStatusTransition):
		return CodeConflict, domain.ErrStatusTransition.Error()
	case errors.Is(err, domain.ErrInvalidStatus):
		return CodeInvalidInput, domain.ErrInvalidStatus.Error()
	case errors.Is(err, domain.ErrNotErasable):
		return CodeConflict, domain.ErrNotErasable.Error()
	case errors.Is(err, domain.ErrInvalidPayload), errors.As(err, &syntaxErr), errors.As(err, &typeErr):
		return CodeInvalidInput, msgInvalidPayload
	case isDuplicateKey(err):
		return CodeAlreadyExists, msgAlreadyExists
	case errors.As(err, &pgErr) && pgErr.Code == pgForeignKeyViolation:
		return CodeConflict, msgReferenced
	case errors.Is(err, errCustomerCheckFailed):
		return CodeInternal, msgCustomerCheck
	case errors.Is(err, errMissingAuthorization):
		return "", errMissingAuthorization.Error()
	default:
		return CodeInternal, msgInternal
	}
}

// errorReply builds the error envelope {"error": <safe message>, "code": <code>}
// (no code for an unauthenticated call).
func errorReply(err error) map[string]string {
	code, message := classifyError(err)
	reply := map[string]string{"error": message}
	if code != "" {
		reply["code"] = code
	}
	return reply
}

// logAndReply logs the raw error with the request's correlation id and returns
// the safe envelope for the caller.
func logAndReply(ctx context.Context, correlationID string, err error) map[string]string {
	slog.ErrorContext(ctx, "rpc request failed", "correlation_id", correlationID, "error", err)
	return errorReply(err)
}
