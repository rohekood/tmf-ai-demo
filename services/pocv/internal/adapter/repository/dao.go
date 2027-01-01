package repository

import (
	"time"
	"tmf/services/pocv/internal/core/domain"
)

// DAO Definitions
type SagaTable struct {
	ID         string  `gorm:"primaryKey;type:uuid"`
	CartID     string  `gorm:"not null;type:uuid;uniqueIndex:uq_saga_instances_active_cart,where:status <> 'COMPLETED' AND status <> 'FAILED' AND status <> 'TIMED_OUT'"`
	CustomerID *string `gorm:"type:text"` // Pointer for NULL support; text so the erasure tombstone id fits (migration 000015)
	OrderID    *string `gorm:"type:uuid"` // Set when Order Management created the order
	// UserID is the user (X-User-ID) that started the saga; '' when unknown.
	UserID      string `gorm:"type:text;not null;default:''"`
	CurrentStep string `gorm:"not null"`
	Status      string `gorm:"not null"`
	Payload     []byte `gorm:"type:jsonb"`
	History     []byte `gorm:"type:jsonb"`
	// CompensationAttempts: release re-sends by the TimeoutMonitor (migration 000009).
	CompensationAttempts int `gorm:"type:integer;not null;default:0"`
	// PaymentMethodToken: the provider token kept until the PAYMENT step uses it (migration 000012);
	// NULL when there is none. Never in the audit rows (the trigger leaves it out).
	PaymentMethodToken *string `gorm:"type:text"`
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

func (SagaTable) TableName() string {
	return "saga_instances"
}

// SagaAliasTable maps an extra saga id (issued to a caller whose checkout was
// folded into an already-running saga) to that saga.
type SagaAliasTable struct {
	AliasID string `gorm:"primaryKey;type:uuid"`
	SagaID  string `gorm:"not null;type:uuid;index"`
}

func (SagaAliasTable) TableName() string {
	return "saga_aliases"
}

type OutboxTable struct {
	ID          string `gorm:"primaryKey;type:uuid"`
	Topic       string `gorm:"not null"`
	Payload     []byte `gorm:"type:jsonb;not null"`
	Headers     []byte `gorm:"type:jsonb"`
	Status      string `gorm:"default:'PENDING'"`
	CreatedAt   time.Time
	ProcessedAt *time.Time
}

func (OutboxTable) TableName() string {
	return "outbox_events"
}

// Mappers
func toDomainSaga(t *SagaTable) *domain.SagaInstance {
	return &domain.SagaInstance{
		ID:                   t.ID,
		CartID:               t.CartID,
		CustomerID:           t.CustomerID,
		UserID:               t.UserID,
		OrderID:              t.OrderID,
		CurrentStep:          domain.SagaStep(t.CurrentStep),
		Status:               domain.SagaStatus(t.Status),
		Payload:              t.Payload,
		History:              t.History,
		CompensationAttempts: t.CompensationAttempts,
		PaymentMethodToken:   deref(t.PaymentMethodToken),
		CreatedAt:            t.CreatedAt,
		UpdatedAt:            t.UpdatedAt,
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// storedToken is the token a saga row keeps: none once the saga is terminal (it has no PAYMENT step
// left to send it in), and NULL, not ”, for none.
func storedToken(d *domain.SagaInstance) *string {
	if d.PaymentMethodToken == "" || d.Status.IsTerminal() {
		return nil
	}
	return &d.PaymentMethodToken
}

func toDAOSaga(d *domain.SagaInstance) *SagaTable {
	return &SagaTable{
		ID:                   d.ID,
		CartID:               d.CartID,
		CustomerID:           d.CustomerID,
		UserID:               d.UserID,
		OrderID:              d.OrderID,
		CurrentStep:          string(d.CurrentStep),
		Status:               string(d.Status),
		Payload:              d.Payload,
		History:              d.History,
		CompensationAttempts: d.CompensationAttempts,
		PaymentMethodToken:   storedToken(d),
		CreatedAt:            d.CreatedAt,
		UpdatedAt:            d.UpdatedAt,
	}
}

func toDAOOutbox(events []domain.OutboxEvent) []OutboxTable {
	out := make([]OutboxTable, len(events))
	for i, e := range events {
		out[i] = OutboxTable{
			ID:        e.ID,
			Topic:     e.Topic,
			Payload:   e.Payload,
			Headers:   e.Headers,
			Status:    e.Status,
			CreatedAt: e.CreatedAt,
		}
	}
	return out
}
