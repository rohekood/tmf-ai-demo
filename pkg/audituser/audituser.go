// Package audituser resolves the identity written to the audit trigger's
// app.current_user setting (docs/architecture/POSTGRES_STANDARDS.md s.5).
//
// The identity is the one the messaging layer propagates (docs/design/01_architecture_eda.md
// s.4.2, GAP-012): the X-User-ID header the consumer stores as rabbitmq.ContextKeyUserID,
// else the "user" header. It is identity only, never a credential or claims. A transaction
// run by a background worker (outbox relay, timeout monitor, batch worker) or on a message
// that carries no identity records the service's own system user, see SystemUser.
package audituser

import (
	"context"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
)

// SystemUser is the audit identity of a service acting on its own behalf (a worker, or a
// message without a user): "system." followed by the service name, e.g. "system.pocv".
func SystemUser(service string) string {
	return "system." + service
}

// FromContext returns the acting user carried by ctx, or fallback (normally SystemUser) when
// there is none. The consumer's typed ContextKeyUserID wins over the raw header keys, and
// X-User-ID over the "user" header. A uuid actor (a customer id) is returned in canonical form
// (erasure.CanonicalCustomerID), so the erasure's exact audit.user_name pseudonymise matches it
// whatever case or braces it arrived in; any other actor (staff, operator, system) is unchanged.
func FromContext(ctx context.Context, fallback string) string {
	keys := []any{
		rabbitmq.ContextKeyUserID,
		rabbitmq.Key(rabbitmq.HeaderUserID),
		rabbitmq.ContextKeyUser,
		rabbitmq.Key(rabbitmq.HeaderUser),
	}
	for _, k := range keys {
		if v, ok := ctx.Value(k).(string); ok && v != "" {
			return erasure.CanonicalCustomerID(v)
		}
	}
	return fallback
}
