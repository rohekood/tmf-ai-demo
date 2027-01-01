package repository

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// AccountTable is a stored TMF666 billing account. customer_id is unique: one account per customer.
type AccountTable struct {
	ID          string `gorm:"primaryKey;type:uuid"`
	CustomerID  string `gorm:"not null;uniqueIndex:idx_billing_accounts_customer"`
	Name        string `gorm:"not null"`
	Description string `gorm:"not null"`
	State       string `gorm:"not null"`
	NameDerived bool   `gorm:"not null"`
	// ErasedAt is when the account was anonymised by its customer's erasure (nil for a live account).
	ErasedAt  *time.Time
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TableName is the billing_accounts table.
func (AccountTable) TableName() string { return "billing_accounts" }

// PaymentTable is a stored TMF676 payment. (account_id, idempotency_key) is unique: a capture
// is retried with the same key.
type PaymentTable struct {
	ID               string `gorm:"primaryKey;type:uuid"`
	AccountID        string `gorm:"type:uuid;not null;uniqueIndex:idx_payments_account_key"`
	IdempotencyKey   string `gorm:"not null;uniqueIndex:idx_payments_account_key"`
	RequestHash      string `gorm:"not null"`
	Name             string `gorm:"not null"`
	Description      string `gorm:"not null"`
	PaymentMethodID  string `gorm:"not null"`
	Currency         string `gorm:"not null"`
	AmountMinor      int64  `gorm:"not null"`
	Status           string `gorm:"not null"`
	GatewayReference string `gorm:"not null"`
	DeclineReason    string `gorm:"not null"`
	PaymentDate      time.Time
	VoidedAt         *time.Time
	RefundedAt       *time.Time
	RefundReference  string `gorm:"not null"`
	// BillID is the customer bill the payment pays (NULL when it names none).
	BillID    *string `gorm:"type:uuid"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TableName is the payments table.
func (PaymentTable) TableName() string { return "payments" }

// PaymentVoidTable is a key a void was received for (see RecordVoid).
type PaymentVoidTable struct {
	IdempotencyKey string `gorm:"primaryKey"`
	Reason         string `gorm:"not null"`
	VoidedAt       time.Time
}

// TableName is the payment_voids table.
func (PaymentVoidTable) TableName() string { return "payment_voids" }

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
func (*OutboxEventModel) TableName() string { return "outbox_events" }

// ConsentTable is a stored consent to recurring charges (see domain.Consent).
type ConsentTable struct {
	ID               string `gorm:"primaryKey;type:uuid"`
	AccountID        string `gorm:"type:uuid;not null"`
	PaymentMethodRef string `gorm:"not null"`
	TextVersion      string `gorm:"not null"`
	Channel          string `gorm:"not null"`
	OrderID          string `gorm:"not null"`
	GivenAt          time.Time
	WithdrawnAt      *time.Time
	CreatedAt        time.Time
	UpdatedAt        time.Time
}

// TableName is the recurring_payment_consents table.
func (ConsentTable) TableName() string { return "recurring_payment_consents" }
