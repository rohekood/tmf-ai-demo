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
// status the endpoint used before services sent codes. product-catalog-management and
// party-management send `code`, and shopping-cart sends NOT_FOUND for cmd.cart.item.remove; the
// other replies fall through to their fallback.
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

// statusLogLevel picks the log level for an error answered with status: 4xx are expected
// client outcomes (a deleted party, a duplicate, invalid input) and log at Info; 5xx
// (e.g. 502 from a service INTERNAL reply) are operator-actionable and log at Warn.
func statusLogLevel(status int) slog.Level {
	if status >= http.StatusInternalServerError {
		return slog.LevelWarn
	}
	return slog.LevelInfo
}

// writeServiceReply writes respBytes as a JSON error response (same {error,
// correlationId} body as writeRPCFailure) when it is an {"error": "..."} envelope and
// reports whether it did. The status comes from replyStatus(code, fallback).
//
// The reply is logged (op, code, status, message) under the same fresh correlation id
// that goes into the body, so a user-reported id can be tied to a log line. op is the
// operation phrase as for writeRPCFailure.
func writeServiceReply(w http.ResponseWriter, op string, respBytes []byte, fallback int) bool {
	var env struct {
		Error *string `json:"error"`
		Code  string  `json:"code"`
	}
	if json.Unmarshal(respBytes, &env) != nil || env.Error == nil {
		return false
	}
	id := uuid.New().String()
	status := replyStatus(env.Code, fallback)
	slog.Log(context.Background(), statusLogLevel(status), "service replied with an error", "operation", op, "code", env.Code, "status", status, "correlation_id", id, "error", *env.Error)
	writeJSON(w, status, rpcFailureBody{Error: *env.Error, CorrelationID: id})
	return true
}

// writeBadRequest answers a malformed client request (missing path id, unreadable or
// invalid body) with the same JSON {error, correlationId} body as writeRPCFailure. The
// message is a fixed, client-safe string; it is logged with the correlation id.
func writeBadRequest(w http.ResponseWriter, msg string) {
	id := uuid.New().String()
	slog.Log(context.Background(), statusLogLevel(http.StatusBadRequest), "bad request", "correlation_id", id, "error", msg)
	writeJSON(w, http.StatusBadRequest, rpcFailureBody{Error: msg, CorrelationID: id})
}
