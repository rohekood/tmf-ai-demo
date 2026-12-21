package domain

import (
	"encoding/json"
	"time"
)

type OutboxEventStatus string

const (
	StatusPending   OutboxEventStatus = "PENDING"
	StatusPublished OutboxEventStatus = "PUBLISHED"
	StatusFailed    OutboxEventStatus = "FAILED"
)

type OutboxEvent struct {
	ID          string            `json:"id"`
	RoutingKey  string            `json:"routing_key"`
	Payload     json.RawMessage   `json:"payload"`
	Headers     json.RawMessage   `json:"headers"` // To store metadata like user context
	Status      OutboxEventStatus `json:"status"`
	CreatedAt   time.Time         `json:"created_at"`
	ProcessedAt *time.Time        `json:"processed_at"`
}
