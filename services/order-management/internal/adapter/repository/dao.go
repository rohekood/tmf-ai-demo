package repository

import "time"

// DAOs mirror the tables; the domain structs carry no persistence tags.

// OrderTable is a stored ProductOrder.
type OrderTable struct {
	ID         string `gorm:"primaryKey;type:uuid"`
	SagaID     string `gorm:"type:uuid;not null;uniqueIndex"`
	CartID     string `gorm:"not null"`
	CustomerID string `gorm:"not null"`
	State      string `gorm:"not null"`
	Kind       string `gorm:"not null;default:purchase"`
	Cart       []byte `gorm:"type:jsonb;not null"`
	CreatedAt  time.Time
	UpdatedAt  time.Time
	// The fulfilment (the service order's state): all NULL until the first report.
	FulfilmentServiceOrderID  *string `gorm:"type:uuid"`
	FulfilmentState           *string
	FulfilmentReason          *string
	FulfilmentAt              *time.Time
	FulfilmentNothingToFulfil bool `gorm:"not null;default:false"`
	// The installation (the completed field work order): both NULL until the visit is reported.
	InstallationWorkOrderID *string `gorm:"type:uuid"`
	InstallationCompletedAt *time.Time
}

// TableName is the order table.
func (OrderTable) TableName() string { return "product_orders" }

// OutboxTable is the transactional outbox.
type OutboxTable struct {
	ID        string `gorm:"primaryKey;type:uuid"`
	Topic     string `gorm:"not null"`
	Payload   []byte `gorm:"type:jsonb;not null"`
	Status    string `gorm:"default:'PENDING'"` // must equal domain.OutboxStatusPending (tags cannot hold consts; guarded by a test)
	CreatedAt time.Time
	// Headers is the JSON object of identity/correlation keys the relay re-attaches (see
	// outboxHeaders); NULL when the message carried none. Never an Authorization.
	Headers []byte `gorm:"type:jsonb"`
}

// TableName is the outbox table.
func (OutboxTable) TableName() string { return "outbox_events" }

// TerminationTable is the product a termination order ends; product_id is unique.
type TerminationTable struct {
	ProductID string `gorm:"primaryKey;type:uuid"`
	OrderID   string `gorm:"type:uuid;not null"`
	CreatedAt time.Time
}

// TableName is the termination table.
func (TerminationTable) TableName() string { return "product_terminations" }
