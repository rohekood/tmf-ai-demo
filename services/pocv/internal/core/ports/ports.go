package ports

import (
	"context"
	"time"

	"tmf/services/pocv/internal/core/domain"
)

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
	// GetCompletedByCartID returns a COMPLETED saga of the cart (the cart was already checked
	// out), or nil.
	GetCompletedByCartID(ctx context.Context, cartID string) (*domain.SagaInstance, error)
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
	// ListHeld returns up to limit HELD sagas whose id is above afterID, in id order (a keyset
	// page: pass the last id of the previous page). It takes no lock: callers re-check each saga
	// under GetForUpdate.
	ListHeld(ctx context.Context, afterID string, limit int) ([]*domain.SagaInstance, error)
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
	// StartSaga starts the saga of a cart checkout with the provider token of the customer's payment
	// method (empty only for a free cart; see the usecase).
	StartSaga(ctx context.Context, cartID, sagaID, paymentMethodToken string) error
	// StartReferredSaga is StartSaga for a checkout whose credit check was referred: the saga starts
	// at ORDER_HOLD and its order is stored held until an operator reviews it.
	StartReferredSaga(ctx context.Context, cartID, sagaID, paymentMethodToken string, referral domain.CreditReferral) error
	// HandleOrderHeld handles evt.order.management.held: the saga waits HELD for the review.
	HandleOrderHeld(ctx context.Context, sagaID, orderID string) error
	// HandleOrderReviewed handles evt.order.management.reviewed: an approval resumes a HELD saga, a
	// rejection fails it (reason is the review's note; domain.ExpiryReason(ref of the history mark) marks the saga
	// monitor's automatic rejection); a conflict or a decision that does not fit the saga is ignored.
	HandleOrderReviewed(ctx context.Context, sagaID, orderID, decision, result, reason string) error
	// StartSagaFromQuote starts the saga of an accepted quote, idempotent on the quote id.
	StartSagaFromQuote(ctx context.Context, q domain.AcceptedQuote) (domain.QuoteHandover, error)
	HandleInventoryReserved(ctx context.Context, sagaID string) error
	HandleInventoryFailed(ctx context.Context, sagaID string) error
	HandlePaymentAuthorized(ctx context.Context, sagaID string) error
	HandlePaymentDeclined(ctx context.Context, sagaID, reason string) error
	HandleInventoryReleased(ctx context.Context, sagaID string) error
	HandleOrderCreated(ctx context.Context, sagaID, orderID string) error
	GetSaga(ctx context.Context, id string) (*domain.SagaInstance, error)
}

// CreditClient asks Credit Check (cmd.credit.check.assess) for a decision. An error means there
// is no decision (timeout, broker down, error envelope, unreadable or unknown answer): callers
// must treat it as a refusal to proceed, never as an approval. domain.ErrCreditCurrencyUnsupported
// is the exception: Credit Check refused the currency, which is a final answer.
type CreditClient interface {
	Assess(ctx context.Context, req domain.CreditRequest) (domain.CreditAssessment, error)
}

// CustomerEraser erases one customer from the service's data (docs/architecture/PERSONAL_DATA.md
// s.4): it anonymises the customer's finished sagas (legal records of the checkout), clears the
// payment token of the running ones (which are anonymised when they end), redacts the audit copies,
// scrubs the outbox rows that name the customer, writes the tombstone and queues the confirmation,
// all in one transaction. It is idempotent: a customer already erased, or unknown, is a success. An
// error is a storage failure and is retried.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) error
}
