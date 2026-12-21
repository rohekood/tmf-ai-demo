package http

import (
	"context"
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
//     through as 422, like the catalog handlers do;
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
		writeJSON(w, http.StatusUnprocessableEntity, rpcFailureBody{Error: reply.msg, CorrelationID: id})
	case errors.Is(err, context.DeadlineExceeded):
		writeJSON(w, http.StatusGatewayTimeout, rpcFailureBody{
			Error: "Failed to " + op + ": the service did not respond in time. Reference: " + id, CorrelationID: id})
	default:
		writeJSON(w, http.StatusInternalServerError, rpcFailureBody{
			Error: "Failed to " + op + ". Reference: " + id, CorrelationID: id})
	}
}
