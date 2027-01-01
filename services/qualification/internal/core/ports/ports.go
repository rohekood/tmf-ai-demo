package ports

import (
	"context"
	"tmf/services/qualification/internal/core/domain"
)

// Primary Port (Use Case)
type CheckEligibilityUseCase interface {
	Execute(ctx context.Context, cmd domain.CheckEligibilityCommand) error
}

// Secondary Ports (Driven Adapters)

type GISClient interface {
	CheckPolygon(ctx context.Context, addr domain.Address) (domain.GISResult, error)
}

type InventoryClient interface {
	GetPortCapacity(ctx context.Context, addr domain.Address) (int, error)
}

type CatalogClient interface {
	GetOffersByCategory(ctx context.Context, category string) ([]domain.EligibleCategory, error)
}

// TransactionManager is owned by the use case layer: Run executes fn in one database
// transaction (committed when fn returns nil, rolled back otherwise) and passes it a context
// that carries the transaction, so every repository call made with that context joins it. The
// audit user (the request's user, else the system user) is set as the transaction's first
// statement. Run called with such a context joins the running transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// OutboxRepository stores the events the outbox worker relays to the broker.
type OutboxRepository interface {
	// Add stores event; called inside TransactionManager.Run so it commits with the state
	// change it announces.
	Add(ctx context.Context, event domain.OutboxEvent) error
}

// CustomerEraser erases one customer from the service's data (docs/architecture/PERSONAL_DATA.md
// s.4): it deletes the customer's qualification sessions, redacts the audit copies, scrubs the
// outbox rows written on behalf of the customer, writes the tombstone and queues the confirmation,
// all in one transaction. It is idempotent: a customer already erased, or unknown, is a success.
// An error is a storage failure and is retried.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) error
}
