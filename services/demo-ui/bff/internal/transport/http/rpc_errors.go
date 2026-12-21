package http

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"

	"github.com/google/uuid"
)

// rpcFailureBody is the JSON error envelope the UI api client parses (it reads `error`).
type rpcFailureBody struct {
	Error         string `json:"error"`
	CorrelationID string `json:"correlationId"`
}

// writeRPCFailure reports a failed RPC/publish to the client without leaking its internals.
//
// The raw error (AMQP, timeout or broker text) is logged with a fresh correlation id and
// only the id plus a fixed message per class reach the client:
//   - an {"error": "..."} reply authored by a backing service (rpcReplyError) is passed
//     through with the status replyStatus maps its `code` to (422 without a code);
//   - an expired deadline becomes 504;
//   - anything else becomes 500.
//
// op is the operation phrase completing "Failed to ...", e.g. "create party".
func writeRPCFailure(w http.ResponseWriter, op string, err error) {
	id := uuid.New().String()
	slog.Error("rpc request failed", "operation", op, "correlation_id", id, "error", err)

	var reply *rpcReplyError
	switch {
	case errors.As(err, &reply):
		writeJSON(w, replyStatus(reply.code, http.StatusUnprocessableEntity), rpcFailureBody{Error: reply.msg, CorrelationID: id})
	case errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusGatewayTimeout, rpcFailureBody{
			Error: "Failed to " + op + ": the service did not respond in time. Reference: " + id, CorrelationID: id})
	default:
		writeJSON(w, http.StatusInternalServerError, rpcFailureBody{
			Error: "Failed to " + op + ". Reference: " + id, CorrelationID: id})
	}
}

// replyStatus maps the machine-readable `code` of a backing service's error reply
// to an HTTP status: NOT_FOUND 404, ALREADY_EXISTS and CONFLICT 409, INTERNAL 502
// (the BFF is a gateway and its upstream failed; the reply text is already
// generic), INVALID_INPUT 422. A missing or unknown code yields fallback, the
// status the endpoint used before services sent codes. Only product-catalog-management
// sends `code` today; the other services fall through to their fallback.
func replyStatus(code string, fallback int) int {
	switch code {
	case "NOT_FOUND":
		return http.StatusNotFound
	case "ALREADY_EXISTS", "CONFLICT":
		return http.StatusConflict
	case "INTERNAL":
		return http.StatusBadGateway
	case "INVALID_INPUT":
		return http.StatusUnprocessableEntity
	default:
		return fallback
	}
}

// writeServiceReply writes respBytes as a JSON error response (same {error,
// correlationId} body as writeRPCFailure) when it is an {"error": "..."} envelope and
// reports whether it did. The status comes from replyStatus(code, fallback).
func writeServiceReply(w http.ResponseWriter, respBytes []byte, fallback int) bool {
	var env struct {
		Error *string `json:"error"`
		Code  string  `json:"code"`
	}
	if json.Unmarshal(respBytes, &env) != nil || env.Error == nil {
		return false
	}
	writeJSON(w, replyStatus(env.Code, fallback), rpcFailureBody{Error: *env.Error, CorrelationID: uuid.New().String()})
	return true
}
