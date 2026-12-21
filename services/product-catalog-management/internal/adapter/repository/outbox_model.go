package repository

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type OutboxEventStatus string

const (
	StatusPending   OutboxEventStatus = "PENDING"
	StatusPublished OutboxEventStatus = "PUBLISHED"
	// StatusFailed is a publish that failed and will be retried once NextAttemptAt passes.
	StatusFailed OutboxEventStatus = "FAILED"
	// StatusDead is terminal: the retry cap was reached and the event is no longer polled.
	StatusDead OutboxEventStatus = "DEAD"
)

type OutboxEventModel struct {
	ID          string            `gorm:"primaryKey;type:uuid"`
	RoutingKey  string            `gorm:"not null"`
	Payload     []byte            `gorm:"type:jsonb;not null"`
	Headers     []byte            `gorm:"type:jsonb"`
	Status      OutboxEventStatus `gorm:"not null;index"`
	CreatedAt   time.Time         `gorm:"autoCreateTime"`
	ProcessedAt *time.Time
	// Attempts counts failed publish attempts.
	Attempts int `gorm:"not null;default:0"`
	// NextAttemptAt is when a FAILED event becomes due again (nil: due immediately).
	NextAttemptAt *time.Time
}

func (m *OutboxEventModel) BeforeCreate(tx *gorm.DB) (err error) {
	if m.ID == "" {
		m.ID = uuid.New().String()
	}
	if m.Status == "" {
		m.Status = StatusPending
	}
	return
}

func (m *OutboxEventModel) TableName() string {
	return "outbox_events"
}
