package domain

import (
	"encoding/json"
	"time"
)

// Outbox statuses.
const (
	OutboxStatusPending   = "PENDING"
	OutboxStatusInFlight  = "IN_FLIGHT"
	OutboxStatusPublished = "PUBLISHED"
)

// RoutingKeyEligibilityChecked is the routing key of the eligibility result event.
const RoutingKeyEligibilityChecked = "evt.qual.checked"

// OutboxEvent is a domain event persisted in the same transaction as the state
// change that caused it; a worker relays it to the broker afterwards.
//
// Headers carries propagation metadata only (correlation ID, user). Bearer
// tokens (Authorization) must never be stored here.
type OutboxEvent struct {
	ID         string
	RoutingKey string
	Payload    json.RawMessage
	Headers    json.RawMessage
	Status     string
	// ClaimToken identifies the worker claim that loaded the event (empty when
	// the event is new); the worker only marks or releases a row it still holds.
	ClaimToken string
	CreatedAt  time.Time
}
