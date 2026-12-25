package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"tmf/services/customer-management/internal/domain"
)

// Machine-readable codes carried in the "code" field of RPC error replies. They
// match the codes the BFF maps to HTTP statuses.
const (
	CodeInvalidInput  = "INVALID_INPUT"
	CodeNotFound      = "NOT_FOUND"
	CodeAlreadyExists = "ALREADY_EXISTS"
	CodeInternal      = "INTERNAL"
)

// Caller-safe messages besides the domain sentinels' own text.
const (
	msgAlreadyExists  = "a customer with these details already exists"
	msgInvalidPayload = "invalid payload"
	msgInternal       = "internal error"
)

// errMissingAuthorization is returned by JWTMiddleware; it carries no code.
var errMissingAuthorization = errors.New("missing Authorization header")

// pgUniqueViolation is the PostgreSQL SQLSTATE for a unique constraint violation.
const pgUniqueViolation = "23505"

// isDuplicateKey reports whether err is a unique or primary key violation.
func isDuplicateKey(err error) bool {
	var pgErr *pgconn.PgError
	return errors.Is(err, gorm.ErrDuplicatedKey) || errors.As(err, &pgErr) && pgErr.Code == pgUniqueViolation
}

// classifyError maps an error to its code and a caller-safe message: domain
// errors keep their sentinel text (never wrapped detail), a unique violation
// becomes ALREADY_EXISTS without the constraint name, malformed JSON is an
// invalid payload and everything else is INTERNAL with a generic message.
func classifyError(err error) (code, message string) {
	var syntaxErr *json.SyntaxError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.Is(err, domain.ErrNotFound):
		return CodeNotFound, domain.ErrNotFound.Error()
	case errors.Is(err, domain.ErrInvalidType):
		return CodeInvalidInput, domain.ErrInvalidType.Error()
	case errors.Is(err, domain.ErrIDRequired):
		return CodeInvalidInput, domain.ErrIDRequired.Error()
	case errors.Is(err, domain.ErrPartyNotFound):
		return CodeInvalidInput, domain.ErrPartyNotFound.Error()
	case errors.Is(err, domain.ErrPartyDeleted):
		return CodeInvalidInput, domain.ErrPartyDeleted.Error()
	case errors.Is(err, domain.ErrPartyDeletionPending):
		return CodeInvalidInput, domain.ErrPartyDeletionPending.Error()
	case errors.Is(err, domain.ErrInvalidPayload), errors.As(err, &syntaxErr), errors.As(err, &typeErr):
		return CodeInvalidInput, msgInvalidPayload
	case isDuplicateKey(err):
		return CodeAlreadyExists, msgAlreadyExists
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
// the safe envelope for the caller. An expected NOT_FOUND (a caller asked for a customer that
// does not exist) is logged at Info: it is the caller's 404, not a fault of this service, and
// must not fill error dashboards. Everything else stays at Error.
func logAndReply(ctx context.Context, correlationID string, err error) map[string]string {
	level := slog.LevelError
	if errors.Is(err, domain.ErrNotFound) {
		level = slog.LevelInfo
	}
	slog.Log(ctx, level, "rpc request failed", "correlation_id", correlationID, "error", err)
	return errorReply(err)
}
