// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"time"

	"tmf/pkg/erasure"
	"tmf/services/service-ordering/internal/core/domain"
)

// Repository stores the service orders. Every write takes the context's transaction
// (TransactionManager.Run), so the audit trigger records who changed what.
type Repository interface {
	// CreateOrder stores the order and its items unless the external id already has an order, and
	// returns the stored one (the existing order when it was not inserted) with whether it was
	// inserted.
	CreateOrder(ctx context.Context, o domain.Order) (stored domain.Order, inserted bool, err error)
	// LockExternalID takes the transaction's advisory lock on the external id, waiting for a
	// transaction that holds it: the create of an order and the cancel of its product order take
	// turns on it even though the order row does not exist yet (nothing to lock).
	LockExternalID(ctx context.Context, externalID string) error
	// RecordProductCancel remembers that the product order with the external id was cancelled
	// before its service order existed; idempotent.
	RecordProductCancel(ctx context.Context, externalID string, at time.Time) error
	// ProductCancelled reports whether RecordProductCancel recorded the external id.
	ProductCancelled(ctx context.Context, externalID string) (bool, error)
	// FindOrder returns the order by id or external id; forUpdate locks its row until the
	// transaction ends, so concurrent state changes of it take turns.
	FindOrder(ctx context.Context, ref domain.OrderRef, forUpdate bool) (domain.Order, error)
	// SaveTransition stores the state of o and of its items after domain.Order.Transition.
	SaveTransition(ctx context.Context, o domain.Order) error
	ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error)
	// ListInProgressSince returns the ids of at most limit orders that wait for an answer too long:
	// inProgress since before cutoff with a resource order still requested, or with an activation
	// requested since before cutoff, oldest first. It reads without a lock: the ids are candidates, LockInProgressSince decides.
	ListInProgressSince(ctx context.Context, cutoff time.Time, limit int) ([]string, error)
	// LockInProgressSince returns the order with the id, locked until the transaction ends, when it
	// is still inProgress since before cutoff, and domain.ErrNotFound when it is not (it moved on)
	// or another transaction holds its lock (an answer or another replica is working on it: the
	// next tick looks again, nothing waits).
	LockInProgressSince(ctx context.Context, id string, cutoff time.Time) (domain.Order, error)
	// CreateRequests stores the resource order requests of a new order.
	CreateRequests(ctx context.Context, reqs []domain.ResourceRequest) error
	// FindRequest returns the request with the external id, domain.ErrNotFound when this service
	// asked for no such resource order.
	FindRequest(ctx context.Context, externalID string) (domain.ResourceRequest, error)
	// ListRequests returns the requests of a service order in item order.
	ListRequests(ctx context.Context, serviceOrderID string) ([]domain.ResourceRequest, error)
	// SaveRequest stores the state and reason of r.
	SaveRequest(ctx context.Context, r domain.ResourceRequest) error
	// CreateActivations stores the activation requests of an order whose resources are allocated.
	CreateActivations(ctx context.Context, acts []domain.Activation) error
	// FindActivation returns the activation with the external id, domain.ErrNotFound when this
	// service asked for no such activation.
	FindActivation(ctx context.Context, externalID string) (domain.Activation, error)
	// ListActivations returns the activations of a service order in item order.
	ListActivations(ctx context.Context, serviceOrderID string) ([]domain.Activation, error)
	// SaveActivation stores the state and reason of a.
	SaveActivation(ctx context.Context, a domain.Activation) error
	// CreateCompensation stores the record of a compensating deactivation unless one exists for its
	// externalId, and reports whether it was inserted (false: it was queued before).
	CreateCompensation(ctx context.Context, c domain.Compensation) (inserted bool, err error)
	// FindCompensation returns the compensation with the external id, domain.ErrNotFound when this
	// service queued no such deactivation; forUpdate locks its row until the transaction ends.
	FindCompensation(ctx context.Context, externalID string, forUpdate bool) (domain.Compensation, error)
	// SaveCompensation stores the state, attempts, reason and update time of c.
	SaveCompensation(ctx context.Context, c domain.Compensation) error
	// ListStaleCompensations returns the external ids of at most limit compensations still
	// requested whose last send was before cutoff, oldest first (candidates, read without a lock).
	ListStaleCompensations(ctx context.Context, cutoff time.Time, limit int) ([]string, error)
	// RecordInstallation stores the completed installation of a product order unless one is stored
	// (the first visit stands) and reports whether it was inserted.
	RecordInstallation(ctx context.Context, i domain.Installation) (inserted bool, err error)
	// InstallationRecorded reports whether the installation of the product order was recorded.
	InstallationRecorded(ctx context.Context, productOrderID string) (bool, error)
	// LockOrdersOfProduct locks and returns every service order of the product order (its own and
	// the retries of a failed one), whatever their state.
	LockOrdersOfProduct(ctx context.Context, productOrderID string) ([]domain.Order, error)
	// MarkAwaitingInstallation stores when the order started to wait for its installation.
	MarkAwaitingInstallation(ctx context.Context, serviceOrderID string, at time.Time) error
	// ListAwaitingInstallationSince returns the ids of at most limit inProgress orders that have
	// waited for their installation since before cutoff, oldest first (candidates, no lock).
	ListAwaitingInstallationSince(ctx context.Context, cutoff time.Time, limit int) ([]string, error)
	// LockAwaitingInstallationSince returns the order locked until the transaction ends when it is
	// still inProgress and waiting for its installation since before cutoff, domain.ErrNotFound when
	// it is not or another transaction holds its lock.
	LockAwaitingInstallationSince(ctx context.Context, id string, cutoff time.Time) (domain.Order, error)
}

// TransactionManager runs fn in one database transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// EventPublisher records the order events. It must be called inside TransactionManager.Run: the
// event commits or rolls back with the state change.
type EventPublisher interface {
	// PublishStateChanged records evt.service.order.state.changed: o is the order in its new
	// state, previous the state it left ("" for a new order).
	PublishStateChanged(ctx context.Context, o domain.Order, previous string) error
	// PublishResourceCreate records cmd.resource.order.create for the request.
	PublishResourceCreate(ctx context.Context, r domain.ResourceRequest) error
	// PublishResourceCancel records cmd.resource.order.cancel for the resource order of r.
	PublishResourceCancel(ctx context.Context, r domain.ResourceRequest, reason string) error
	// PublishActivationCreate records cmd.service.activation.create for the activation.
	PublishActivationCreate(ctx context.Context, a domain.Activation) error
	// PublishDeactivationCreate records cmd.service.deactivation.create for the deactivation a
	// (an activation of a delete item, a.TargetExternalID naming the activation it undoes).
	PublishDeactivationCreate(ctx context.Context, a domain.Activation) error
	// PublishCompensationAlert records evt.service.order.jeopardy.alert.created for a compensation
	// that failed or was abandoned: a configuration that stays on the network.
	PublishCompensationAlert(ctx context.Context, c domain.Compensation) error
}

// Ordering is what the command handlers and the REST handlers call.
type Ordering interface {
	// CreateOrder stores the service order, once per external id: it reports whether the order is
	// new (false: the stored order of that external id is returned unchanged).
	CreateOrder(ctx context.Context, r domain.OrderRequest) (order domain.Order, created bool, err error)
	// Transition moves the order to the requested state; a request for the state it is in is
	// answered with the order unchanged and announces nothing.
	Transition(ctx context.Context, r domain.TransitionRequest) (domain.Order, error)
	// ApplyResourceAnswer applies evt.resource.order.completed or .failed to the service order
	// that asked for the resource order: the answer of an order this service did not ask for is
	// ignored, a redelivery changes nothing.
	ApplyResourceAnswer(ctx context.Context, a domain.ResourceAnswer) error
	// ApplyActivationResult applies evt.service.activation.completed or .failed to the service
	// order that asked for the activation: the last completed result completes the order, a
	// failed one fails it with the reason. A result of an activation this service did not ask for,
	// a redelivery, and a result after the order failed, timed out or was cancelled are ignored.
	ApplyActivationResult(ctx context.Context, r domain.ActivationResult) error
	// CancelForProductOrder cancels the service order whose external id is the product order's id,
	// which releases its resources like a REST cancel. An order that is final already, or that no
	// order of this service belongs to, is left alone (no error): the event is idempotent. A cancel
	// that finds no service order yet is recorded, and CreateOrder honours it: the order it stores
	// for that external id is cancelled at once.
	CancelForProductOrder(ctx context.Context, productOrderID string) error
	// RetryFailedOrder places a new service order, under the externalId derived from the ticket, with
	// the items of the failed order of a resolved fallout ticket; idempotent per ticket. An order
	// that did not fail, and a product order that was cancelled, are left alone; an order this
	// service does not know is domain.ErrNotFound.
	RetryFailedOrder(ctx context.Context, cmd domain.RetryCommand) error
	// RecordInstallation notes that the installation visit of the product order was completed
	// (evt.order.management.installation.completed) and completes the service order that waited for
	// it with every activation passed; either order of the two arrivals completes it once. The visit
	// of a cancelled order is only logged. Idempotent.
	RecordInstallation(ctx context.Context, cmd domain.InstallationCommand) error
	GetOrder(ctx context.Context, id string) (domain.Order, error)
	ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error)
}

// FulfilmentTimeout is what the fulfilment timeout monitor calls.
type FulfilmentTimeout interface {
	// ExpireStale fails the orders that have waited longer than timeout for the answers of their
	// resource orders or the results of their activations, releasing the resources, and returns how many it failed. An order that
	// moved on, or that another transaction is working on, is left alone.
	ExpireStale(ctx context.Context, timeout time.Duration) (int, error)
	// RetryCompensations sends again the compensating deactivations that were not answered within
	// timeout (at most domain.MaxCompensationAttempts sends each) and abandons, with an alert, those
	// still unanswered after the last one; it returns how many it resent and abandoned.
	RetryCompensations(ctx context.Context, timeout time.Duration) (retried, abandoned int, err error)
	// ExpireAwaitingInstallation fails the orders whose activations all passed and that have waited
	// longer than timeout for their installation visit, taking their configuration down; it returns
	// how many it failed.
	ExpireAwaitingInstallation(ctx context.Context, timeout time.Duration) (int, error)
}

// ErasureGuard answers whether a customer was erased (docs/architecture/PERSONAL_DATA.md 4.5), for
// the writes that could recreate what the erase removed. Every method needs a transaction
// (TransactionManager.Run).
type ErasureGuard interface {
	// IsErased reports whether the tombstone ledger holds the customer. It takes the customer's lock
	// until the end of the transaction, so an order that read "not erased" cannot commit after an
	// erase that already looked for the customer's orders.
	IsErased(ctx context.Context, customerID string) (bool, error)
	// ActAsSystem attributes the rest of the transaction to the system user in the audit trail (and
	// so leaves the user out of the outbox headers), for the write of an erased customer's order: the
	// acting user of the message may be the customer.
	ActAsSystem(ctx context.Context) error
}

// ErasureStore holds the data operations of the erase of a customer. Every method needs a
// transaction (TransactionManager.Run): the erase is one local transaction (4.3).
type ErasureStore interface {
	ErasureGuard
	// Erase takes the customer's lock (ids[0], the canonical id) and, in this order, scrubs the outbox
	// rows naming the customer (4.9), removes the place id characteristics of the customer's order
	// items, replaces the customer id of the orders by tombstone, and redacts the audit rows (4.8).
	// ids are the forms of the id the orders may be stored under (the canonical one first: orders
	// written before the id was canonicalised may hold another form). It is idempotent.
	Erase(ctx context.Context, ids []string, tombstone string) (domain.ErasureResult, error)
	// RecordErased writes the customer to the tombstone ledger (4.5).
	RecordErased(ctx context.Context, customerID string) error
	// QueueConfirmation stores evt.privacy.customer.erased in the outbox (4.10), without a user.
	QueueConfirmation(ctx context.Context, c erasure.Confirmation) error
}

// ErasureUseCase is what the evt.customer.deleted consumer needs.
type ErasureUseCase interface {
	// EraseCustomer erases the customer and queues the confirmation, in one transaction. It is
	// idempotent; any error is retried.
	EraseCustomer(ctx context.Context, customerID string) error
}
