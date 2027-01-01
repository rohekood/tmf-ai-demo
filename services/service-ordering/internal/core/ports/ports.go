// Package ports declares what the use cases need from the outside and what they offer the adapters.
package ports

import (
	"context"
	"time"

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
}
