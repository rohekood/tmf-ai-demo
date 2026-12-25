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
