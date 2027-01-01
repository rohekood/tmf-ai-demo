package repository

import (
	"encoding/json"
	"time"

	"tmf/services/customer-engagement/internal/core/domain"
)

// MessageModel is the communication_messages row.
type MessageModel struct {
	ID          string `gorm:"primaryKey;type:uuid"`
	Type        string
	ChannelType string
	State       string
	Subject     string
	Content     string
	CustomerID  string
	// OrderID, BillID and AppointmentID are NULL for the other kinds of message (exactly one is set).
	OrderID       *string `gorm:"type:uuid"`
	BillID        *string `gorm:"type:uuid"`
	AppointmentID *string `gorm:"type:uuid"`
	CreatedAt     time.Time
	SendTime      *time.Time
	Attempts      int
	ClaimedAt     *time.Time
}

// nilIfEmpty is the NULL of an id the message does not have.
func nilIfEmpty(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// orEmpty is the id of a nullable column, "" for NULL.
func orEmpty(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// TableName is the table of the model.
func (MessageModel) TableName() string { return "communication_messages" }

func messageModel(m domain.Message) MessageModel {
	return MessageModel{
		ID: m.ID, Type: m.Type, ChannelType: m.ChannelType, State: m.State, Subject: m.Subject,
		Content: m.Content, CustomerID: m.CustomerID, OrderID: nilIfEmpty(m.OrderID), BillID: nilIfEmpty(m.BillID),
		AppointmentID: nilIfEmpty(m.AppointmentID),
		CreatedAt:     m.CreatedAt, SendTime: m.SendTime, Attempts: m.Attempts, ClaimedAt: m.ClaimedAt,
	}
}

func (m MessageModel) toDomain() domain.Message {
	out := domain.Message{
		ID: m.ID, Type: m.Type, ChannelType: m.ChannelType, State: m.State, Subject: m.Subject,
		Content: m.Content, CustomerID: m.CustomerID, OrderID: orEmpty(m.OrderID), BillID: orEmpty(m.BillID),
		AppointmentID: orEmpty(m.AppointmentID),
		CreatedAt:     m.CreatedAt.UTC(), Attempts: m.Attempts,
	}
	if m.SendTime != nil {
		t := m.SendTime.UTC()
		out.SendTime = &t
	}
	if m.ClaimedAt != nil {
		t := m.ClaimedAt.UTC()
		out.ClaimedAt = &t
	}
	return out
}

// AccountModel is the loyalty_accounts row.
type AccountModel struct {
	ID         string `gorm:"primaryKey;type:uuid"`
	CustomerID string
	Balance    int64
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// TableName is the table of the model.
func (AccountModel) TableName() string { return "loyalty_accounts" }

func (m AccountModel) toDomain() domain.LoyaltyAccount {
	return domain.LoyaltyAccount{
		ID: m.ID, CustomerID: m.CustomerID, Balance: m.Balance, CreatedAt: m.CreatedAt.UTC(), UpdatedAt: m.UpdatedAt.UTC(),
	}
}

// TransactionModel is the loyalty_transactions row (the ledger; an accrual is also a lot whose
// Remaining points are still unspent). Seq orders entries created in the same instant.
type TransactionModel struct {
	ID         string `gorm:"primaryKey;type:uuid"`
	Seq        int64  `gorm:"->"`
	CustomerID string
	Type       string
	Points     int64
	Remaining  int64
	OrderID    *string `gorm:"type:uuid"`
	Reference  *string
	ExpiresAt  *time.Time
	CreatedAt  time.Time
}

// TableName is the table of the model.
func (TransactionModel) TableName() string { return "loyalty_transactions" }

func (m TransactionModel) toDomain() domain.Transaction {
	out := domain.Transaction{ID: m.ID, CustomerID: m.CustomerID, Type: m.Type, Points: m.Points, CreatedAt: m.CreatedAt.UTC()}
	if m.OrderID != nil {
		out.OrderID = *m.OrderID
	}
	if m.Reference != nil {
		out.Reference = *m.Reference
	}
	if m.ExpiresAt != nil {
		t := m.ExpiresAt.UTC()
		out.ExpiresAt = &t
	}
	return out
}

// AccrualModel is the loyalty_accruals row.
type AccrualModel struct {
	ID         string `gorm:"primaryKey;type:uuid"`
	CustomerID string
	OrderID    string `gorm:"type:uuid"`
	Points     int64
	Basis      string
	// CustomerType is B2C or B2B; empty (stored NULL) for an accrual of before it was recorded.
	CustomerType *string
	Currency     string
	CreatedAt    time.Time
}

// TableName is the table of the model.
func (AccrualModel) TableName() string { return "loyalty_accruals" }

// DeadLetterModel is the dead_lettered_completions row.
type DeadLetterModel struct {
	OrderID        string `gorm:"primaryKey;type:uuid"`
	CustomerID     string
	Items          []byte `gorm:"type:jsonb"`
	Reason         string
	Detail         string
	State          string
	DeadLetteredAt time.Time
	Replays        int
	ReplayedAt     *time.Time
}

// TableName is the table of the model.
func (DeadLetterModel) TableName() string { return "dead_lettered_completions" }

func (m DeadLetterModel) toDomain() domain.DeadLetter {
	out := domain.DeadLetter{
		OrderID: m.OrderID, CustomerID: m.CustomerID, Items: json.RawMessage(m.Items), Reason: m.Reason,
		Detail: m.Detail, State: m.State, DeadLetteredAt: m.DeadLetteredAt.UTC(), Replays: m.Replays,
	}
	if m.ReplayedAt != nil {
		t := m.ReplayedAt.UTC()
		out.ReplayedAt = &t
	}
	return out
}
