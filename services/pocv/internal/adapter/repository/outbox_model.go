package repository

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

const (
	StatusPending   = "PENDING"
	StatusPublished = "PUBLISHED"
	// StatusFailed is a publish that failed and is retried once NextAttemptAt has passed.
	StatusFailed = "FAILED"
	// StatusDead is terminal: the retry cap was reached and the worker no longer polls the row.
	StatusDead = "DEAD"
	// StatusSkippedStale is terminal: a saga step command whose saga had moved on (timed out,
	// terminal, compensating or at another step) was deliberately not published.
	StatusSkippedStale = "SKIPPED_STALE"
)

type OutboxEventModel struct {
	ID          uuid.UUID `gorm:"type:uuid;primaryKey"`
	Topic       string    `gorm:"column:topic;not null"`
	Payload     []byte    `gorm:"type:jsonb;not null"`
	Headers     []byte    `gorm:"type:jsonb"`
	Status      string    `gorm:"index;default:'PENDING'"`
	CreatedAt   time.Time
	ProcessedAt *time.Time
	// Attempts counts failed publish attempts.
	Attempts int `gorm:"not null;default:0"`
	// NextAttemptAt is when a FAILED event becomes due again (nil: due immediately).
	NextAttemptAt *time.Time
}

func (OutboxEventModel) TableName() string {
	return "outbox_events"
}

func NewOutboxEvent(topic string, payload any, headers map[string]string) (*OutboxEventModel, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}

	// Marshalling a map[string]string cannot fail, so the error is not returned.
	headerBytes, _ := json.Marshal(headers)

	return &OutboxEventModel{
		ID:        uuid.New(),
		Topic:     topic,
		Payload:   data,
		Headers:   headerBytes,
		Status:    StatusPending,
		CreatedAt: time.Now().UTC(),
	}, nil
}
