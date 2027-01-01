package repository

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// OutboxEventStatus is the state of an outbox row.
type OutboxEventStatus string

const (
	StatusPending   OutboxEventStatus = "PENDING"
	StatusPublished OutboxEventStatus = "PUBLISHED"
	// StatusFailed is a publish that failed and will be retried once NextAttemptAt passes.
	StatusFailed OutboxEventStatus = "FAILED"
	// StatusDead is terminal: the retry cap was reached and the event is no longer polled.
	StatusDead OutboxEventStatus = "DEAD"
)

// OutboxEventModel is a row of outbox_events: an event written in the transaction of the state
// change it reports and relayed to the broker afterwards.
type OutboxEventModel struct {
	ID         string            `gorm:"primaryKey;type:uuid"`
	RoutingKey string            `gorm:"not null"`
	Payload    []byte            `gorm:"type:jsonb;not null"`
	Headers    []byte            `gorm:"type:jsonb"`
	Status     OutboxEventStatus `gorm:"not null"`
	CreatedAt  time.Time         `gorm:"autoCreateTime"`
	// ProcessedAt is when the event was published.
	ProcessedAt *time.Time
	// Attempts counts failed publish attempts.
	Attempts int `gorm:"not null;default:0"`
	// NextAttemptAt is when a FAILED event becomes due again (nil: due immediately).
	NextAttemptAt *time.Time
}

// BeforeCreate assigns the id and the PENDING status of a new row.
func (m *OutboxEventModel) BeforeCreate(*gorm.DB) error {
	if m.ID == "" {
		m.ID = uuid.NewString()
	}
	if m.Status == "" {
		m.Status = StatusPending
	}
	return nil
}

// TableName is outbox_events.
func (m *OutboxEventModel) TableName() string { return "outbox_events" }
