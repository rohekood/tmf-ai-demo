package ports

import (
	"context"
	"time"

	"tmf/services/pocv/internal/core/domain"
)

type OrderRepository interface {
	Create(ctx context.Context, order *domain.Order) error
	GetByID(ctx context.Context, id string) (*domain.Order, error)
	UpdateStatus(ctx context.Context, id string, status string) error
}

type OrderUseCase interface {
	SubmitOrder(ctx context.Context, cmd domain.SubmitOrderCommand) (*domain.Order, error)
	HandleInventoryReserved(ctx context.Context, orderID string) error
	HandleInventoryFailed(ctx context.Context, orderID string, reason string) error
}

// TransactionManager is owned by the use case layer: Run executes fn in one database
// transaction (committed when fn returns nil, rolled back otherwise) and passes it a context
// that carries the transaction, so every repository call made with that context joins it. The
// audit user (the request's user, else the system user) is set as the transaction's first
// statement. Run called with such a context joins the running transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// SagaRepository writes (Create, Update, CreateAlias) join the transaction in ctx; use cases
// call them inside TransactionManager.Run.
type SagaRepository interface {
	// GetActiveByCartID returns the non-terminal saga for the cart, or nil.
	GetActiveByCartID(ctx context.Context, cartID string) (*domain.SagaInstance, error)
	Create(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error
	Get(ctx context.Context, id string) (*domain.SagaInstance, error)
	// GetForUpdate is Get that locks the saga row (SELECT ... FOR UPDATE) until the
	// surrounding transaction from TransactionManager.Run ends, so concurrent handlers of the same
	// saga run one after the other.
	GetForUpdate(ctx context.Context, id string) (*domain.SagaInstance, error)
	Update(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error
	// ListStalePendingIDs returns the ids of up to limit sagas whose status is one
	// of statuses and whose updated_at is before cutoff, oldest first. It takes no
	// lock: callers re-check each saga under GetForUpdate.
	ListStalePendingIDs(ctx context.Context, statuses []domain.SagaStatus, cutoff time.Time, limit int) ([]string, error)
	// CreateAlias records aliasID as another id under which sagaID can be queried.
	// It is idempotent.
	CreateAlias(ctx context.Context, aliasID, sagaID string) error
	// GetByAlias returns the saga that aliasID points to, or nil.
	GetByAlias(ctx context.Context, aliasID string) (*domain.SagaInstance, error)
}

type CartClient interface {
	GetCart(ctx context.Context, id string) (map[string]any, error)
}

type SagaUseCase interface {
	StartSaga(ctx context.Context, cartID, sagaID string) error
	HandleInventoryReserved(ctx context.Context, sagaID string) error
	HandleInventoryFailed(ctx context.Context, sagaID string) error
	HandlePaymentAuthorized(ctx context.Context, sagaID string) error
	HandlePaymentDeclined(ctx context.Context, sagaID string) error
	HandleInventoryReleased(ctx context.Context, sagaID string) error
	HandleOrderCreated(ctx context.Context, sagaID, orderID string) error
	GetSaga(ctx context.Context, id string) (*domain.SagaInstance, error)
}
