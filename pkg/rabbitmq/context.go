package rabbitmq

import (
	"context"

	amqp "github.com/rabbitmq/amqp091-go"
)

// injectContextHeaders injects values from context into AMQP headers
func injectContextHeaders(ctx context.Context) amqp.Table {
	headers := amqp.Table{}

	// Standard keys used in application
	if val, ok := ctx.Value(Key(HeaderCorrelationID)).(string); ok {
		headers[HeaderCorrelationID] = val
	}
	if val, ok := ctx.Value(ContextKeyCorrelationID).(string); ok {
		// Fallback or override
		headers[HeaderCorrelationID] = val
	}
	if val, ok := ctx.Value(Key(HeaderUserID)).(string); ok {
		headers[HeaderUserID] = val
	}
	// The consumer stores a received X-User-ID under the typed key, so a handler
	// that publishes in turn carries the originating user forward.
	if val, ok := ctx.Value(ContextKeyUserID).(string); ok {
		headers[HeaderUserID] = val
	}

	// Additional keys to satisfy tests
	if val, ok := ctx.Value(ContextKeyUser).(string); ok {
		headers[HeaderUser] = val
	}
	// The caller's bearer token is forwarded only when a handler put it into the context from a
	// live delivery (customer-management stores the incoming Authorization under this key), so
	// request-time RPCs and commands carry it on. No outbox relay sets it: relays build their
	// context from the stored row, which holds the acting user only (GAP-012), so a token never
	// goes out of a row. There is deliberately no plain-string "authorization" key: no service
	// sets one, and a stored value must never become a header by that route.
	if val, ok := ctx.Value(Key(HeaderAuthorization)).(string); ok {
		headers[HeaderAuthorization] = val
	}

	return headers
}

// extractContextHeaders extracts AMQP headers into context
func extractContextHeaders(headers amqp.Table) context.Context {
	ctx := context.Background()
	if headers == nil {
		return ctx
	}

	for k, v := range headers {
		if val, ok := v.(string); ok {
			ctx = context.WithValue(ctx, Key(k), val)
		}
	}
	return ctx
}
