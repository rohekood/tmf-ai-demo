// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"time"

	"tmf/services/customer-engagement/internal/core/domain"
)

// Repository stores messages, accounts and accruals. Every write takes the context's transaction
// (TransactionManager.Run), so the audit trigger records who changed what.
type Repository interface {
	// CreateMessage inserts m unless the order already has a message of that type, and returns the
	// stored message (the existing one when it was not inserted) with whether it was inserted.
	CreateMessage(ctx context.Context, m domain.Message) (stored domain.Message, inserted bool, err error)
	// MarkMessageSent moves the message to completed at sentAt.
	MarkMessageSent(ctx context.Context, id string, sentAt time.Time) error
	GetMessage(ctx context.Context, id string) (domain.Message, error)
	// ListMessages returns the customer's messages, newest first, and their total.
	ListMessages(ctx context.Context, customerID string, offset, limit int) ([]domain.Message, int64, error)

	// Accrue records a and adds its points to the customer's account, in one step, unless the
	// order already accrued: it reports whether it did (false for a duplicate, nothing changed).
	Accrue(ctx context.Context, a domain.Accrual, accountID string) (accrued bool, err error)
	GetAccount(ctx context.Context, id string) (domain.LoyaltyAccount, error)
	// ListAccounts returns the customer's account (none before the first completed order).
	ListAccounts(ctx context.Context, customerID string) ([]domain.LoyaltyAccount, error)
}

// TransactionManager runs fn in one database transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// Channel delivers a message to its receiver. The first slice has one implementation, the mock
// channel that writes a redacted line to the log.
type Channel interface {
	Send(ctx context.Context, m domain.Message) error
}

// Engagement is what the event handlers and the REST handlers call.
type Engagement interface {
	// OrderCreated sends the order-created notification, once per order.
	OrderCreated(ctx context.Context, e domain.OrderEvent) error
	// OrderCompleted sends the order-completed notification and accrues the order's points, each
	// once per order.
	OrderCompleted(ctx context.Context, e domain.OrderEvent) error

	GetMessage(ctx context.Context, id string) (domain.Message, error)
	ListMessages(ctx context.Context, customerID string, offset, limit int) ([]domain.Message, int64, error)
	GetAccount(ctx context.Context, id string) (domain.LoyaltyAccount, error)
	ListAccounts(ctx context.Context, customerID string) ([]domain.LoyaltyAccount, error)
}
