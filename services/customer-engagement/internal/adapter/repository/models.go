package repository

import (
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
	OrderID     string `gorm:"type:uuid"`
	CreatedAt   time.Time
	SendTime    *time.Time
	Attempts    int
}

// TableName is the table of the model.
func (MessageModel) TableName() string { return "communication_messages" }

func messageModel(m domain.Message) MessageModel {
	return MessageModel{
		ID: m.ID, Type: m.Type, ChannelType: m.ChannelType, State: m.State, Subject: m.Subject,
		Content: m.Content, CustomerID: m.CustomerID, OrderID: m.OrderID, CreatedAt: m.CreatedAt, SendTime: m.SendTime, Attempts: m.Attempts,
	}
}

func (m MessageModel) toDomain() domain.Message {
	out := domain.Message{
		ID: m.ID, Type: m.Type, ChannelType: m.ChannelType, State: m.State, Subject: m.Subject,
		Content: m.Content, CustomerID: m.CustomerID, OrderID: m.OrderID, CreatedAt: m.CreatedAt.UTC(), Attempts: m.Attempts,
	}
	if m.SendTime != nil {
		t := m.SendTime.UTC()
		out.SendTime = &t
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

// AccrualModel is the loyalty_accruals row.
type AccrualModel struct {
	ID         string `gorm:"primaryKey;type:uuid"`
	CustomerID string
	OrderID    string `gorm:"type:uuid"`
	Points     int64
	Basis      string
	Currency   string
	CreatedAt  time.Time
}

// TableName is the table of the model.
func (AccrualModel) TableName() string { return "loyalty_accruals" }
