package domain

import (
	"encoding/json"
	"time"
)

type OutboxEvent struct {
	ID          string          `json:"id"`
	RoutingKey  string          `json:"routing_key"`
	Payload     json.RawMessage `json:"payload"`
	Headers     json.RawMessage `json:"headers"`
	Status      string          `json:"status"` // PENDING, PUBLISHED, FAILED
	CreatedAt   time.Time       `json:"createdAt"`
	ProcessedAt *time.Time      `json:"processedAt,omitempty"`
}
