package repository

import "time"

// AgreementTable is a stored TMF651 agreement. order_id is unique: the event that creates the
// agreement is delivered at least once. Items and Terms are JSON arrays.
type AgreementTable struct {
	ID                      string `gorm:"primaryKey;type:uuid"`
	OrderID                 string `gorm:"type:uuid;not null;uniqueIndex:idx_agreements_order"`
	SagaID                  string `gorm:"not null"`
	CustomerID              string `gorm:"not null"`
	Name                    string `gorm:"not null"`
	AgreementType           string `gorm:"not null"`
	Version                 int    `gorm:"not null"`
	Items                   string `gorm:"type:jsonb;not null"`
	Terms                   string `gorm:"type:jsonb;not null"`
	ValidFrom               time.Time
	ValidUntil              time.Time
	SignatureState          string `gorm:"not null"`
	SignatureRepresentation string `gorm:"not null"`
	SignedAt                *time.Time
	CreatedAt               time.Time
	UpdatedAt               time.Time
}

// TableName is the agreements table.
func (AgreementTable) TableName() string { return "agreements" }

// PendingOrderTable is a completed order whose agreement is still to be created.
type PendingOrderTable struct {
	OrderID   string `gorm:"primaryKey;type:uuid"`
	SagaID    string `gorm:"not null"`
	LastError string `gorm:"not null"`
	CreatedAt time.Time
	UpdatedAt time.Time
}

// TableName is the pending order table.
func (PendingOrderTable) TableName() string { return "pending_orders" }
