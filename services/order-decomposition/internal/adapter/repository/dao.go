package repository

import "time"

// DAOs mirror the tables; the domain structs carry no persistence tags.

// DecompositionTable is a stored decomposition. order_id is unique: the event that triggers it is
// delivered at least once. ServiceOrder and UnmappedItems are JSON.
type DecompositionTable struct {
	ID            string `gorm:"primaryKey;type:uuid"`
	OrderID       string `gorm:"type:uuid;not null;uniqueIndex:idx_decompositions_order"`
	SagaID        string `gorm:"not null"`
	CustomerID    string `gorm:"not null"`
	ServiceOrder  string `gorm:"type:jsonb;not null"`
	UnmappedItems string `gorm:"type:jsonb;not null"`
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// TableName is the decompositions table.
func (DecompositionTable) TableName() string { return "decompositions" }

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
