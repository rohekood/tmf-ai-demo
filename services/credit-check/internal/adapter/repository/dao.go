package repository

import "time"

// CreditHistoryTable mirrors the credit_history table (migration 000001).
type CreditHistoryTable struct {
	CustomerID           string `gorm:"primaryKey"`
	CustomerSince        *time.Time
	DefaultsLast24Months int `gorm:"column:defaults_last_24_months"`
	ArrearsAmount        float64
	CreatedAt            time.Time
	UpdatedAt            time.Time
}

// TableName is the credit-history table.
func (CreditHistoryTable) TableName() string { return "credit_history" }

// CreditExemptionTable mirrors the credit_exemptions table (migration 000003).
type CreditExemptionTable struct {
	ID         string `gorm:"primaryKey"`
	CustomerID string
	Currency   string
	Reason     string
	GrantedBy  string
	ValidFrom  time.Time
	ValidUntil *time.Time
	RevokedAt  *time.Time
	RevokedBy  *string
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// TableName is the credit-exemptions table.
func (CreditExemptionTable) TableName() string { return "credit_exemptions" }
