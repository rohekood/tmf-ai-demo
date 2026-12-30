package repository

import "time"

// AccountTable is a stored TMF666 billing account. customer_id is unique: one account per customer.
type AccountTable struct {
	ID          string `gorm:"primaryKey;type:uuid"`
	CustomerID  string `gorm:"not null;uniqueIndex:idx_billing_accounts_customer"`
	Name        string `gorm:"not null"`
	Description string `gorm:"not null"`
	State       string `gorm:"not null"`
	NameDerived bool   `gorm:"not null"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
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
