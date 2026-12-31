// Package ports declares what the use cases need from the outside: the order repository.
package ports

import (
	"context"
	"time"

	"tmf/services/order-management/internal/core/domain"
)

// Repository is the secondary port: the orders and the transactional outbox.
type Repository interface {
	// CreateOrder stores order unless an order already exists for its SagaID, and in the same
	// transaction queues the outbox event built by created for the order that holds that saga:
	// the new one, or the existing one on a redelivery (the reply is repeated, at-least-once, unless an earlier reply for the saga is still unpublished).
	CreateOrder(ctx context.Context, order domain.ProductOrder, created func(domain.ProductOrder) domain.OutboxEvent) (domain.ProductOrder, error)
	// CreateTermination stores the termination order (state completed, kind termination) and, in the
	// same transaction, claims every product it ends and queues the event built by created. For each
	// product it reads the order that sold it (domain.CheckOriginal decides: a service order that is
	// not at its end, or an order unknown here, is domain.ErrNotTerminable) and refuses, with
	// domain.ErrNotTerminable, a product another termination order already claimed. Nothing is stored
	// on a refusal.
	CreateTermination(ctx context.Context, order domain.ProductOrder, products []domain.OwnedProduct, created func(domain.ProductOrder) domain.OutboxEvent) error
	// CancelOrder cancels the order with the id and in the same transaction queues the outbox
	// event built by answer for the stored order and the result: CancelResultCancelled (it was not
	// cancelled and is now), CancelResultAlreadyCancelled (nothing changed) or CancelResultNotFound
	// (no such order, answered with the zero order). The event is queued in every case and the call is idempotent. at is the cancel time
	// stamped on the order (updated_at), so it agrees with the clock behind the event.
	CancelOrder(ctx context.Context, orderID string, at time.Time, answer func(order domain.ProductOrder, result string) domain.OutboxEvent) error
	// RequestCancel applies a cancel request to the order with the id: the order row is locked,
	// domain.RequestCancel decides, and when it is domain.CancelResultCancelled the order is updated
	// (state cancelled, updated_at = at). In every allowed case (cancelled, already_cancelled) the
	// outbox event built by answer for the stored order and the result is queued in the same
	// transaction. It returns the result; domain.ErrNotCancellable (wrapped) changes and queues
	// nothing, and an unknown order is domain.ErrNotFound.
	RequestCancel(ctx context.Context, orderID string, at time.Time, answer func(order domain.ProductOrder, result string) domain.OutboxEvent) (string, error)
	// CompleteOrder completes the acknowledged order with the id and in the same transaction
	// queues the outbox event built by completed for it (from the stored order, which carries the
	// customer and the items). It returns domain.CompleteResultCompleted for that transition,
	// domain.CompleteResultAlreadyCompleted for a completed order and domain.CompleteResultCancelled
	// for a cancelled one (both: nothing changes and nothing is queued), or domain.ErrNotFound. The
	// order row is locked, so concurrent calls cannot both queue the event. at is the completion time
	// stamped on the order (updated_at).
	CompleteOrder(ctx context.Context, orderID string, at time.Time, completed func(domain.ProductOrder) domain.OutboxEvent) (string, error)
	// ReviewOrder applies the review decision (domain.DecisionApproved or DecisionRejected) to the
	// order with the id: the order row is locked, domain.Review decides the transition, and in the
	// same transaction the order is updated (updated_at = at) when the decision applied and the
	// outbox event built by answer for the stored order and the result (domain.ReviewResult*) is
	// queued, in every case, so a repeated decision re-answers. It returns domain.ErrNotFound for an
	// unknown order.
	ReviewOrder(ctx context.Context, orderID, decision string, at time.Time, answer func(order domain.ProductOrder, result string) domain.OutboxEvent) error
	// RecordFulfilment records the service order state in cmd on the order cmd.OrderID names:
	// the order row is locked, domain.ApplyFulfilment decides, and when it is domain.FulfilmentApplied
	// the fulfilment columns are updated (updated_at = at) and, in the same transaction, the outbox
	// event built by changed for the updated order and the fulfilment state it replaced ("" when none)
	// is queued. It returns the result; a duplicate or stale event changes and queues nothing. An
	// unknown order is domain.ErrNotFound. The order's own state never changes.
	RecordFulfilment(ctx context.Context, cmd domain.FulfilmentCommand, at time.Time, changed func(order domain.ProductOrder, previous string) domain.OutboxEvent) (string, error)
	// RecordInstallation records the completed work order in cmd on the order cmd.OrderID names: the
	// order row is locked, domain.ApplyInstallation decides, and when it is domain.InstallationApplied
	// the installation columns are updated (updated_at = at) and, in the same transaction, the outbox
	// event built by installed for the updated order is queued. It returns the result and the order's
	// state when it was recorded (so the caller can tell that a cancelled order was visited); a
	// duplicate changes and queues nothing. An unknown order is domain.ErrNotFound. The order's own
	// state never changes.
	RecordInstallation(ctx context.Context, cmd domain.InstallationCommand, at time.Time, installed func(order domain.ProductOrder) domain.OutboxEvent) (result, orderState string, err error)
	// GetOrder returns the order with the id, or domain.ErrNotFound.
	GetOrder(ctx context.Context, id string) (domain.ProductOrder, error)
	// ListOrders returns the orders the filter selects, newest first.
	ListOrders(ctx context.Context, filter domain.OrderFilter, offset, limit int) ([]domain.ProductOrder, error)
	// PruneOutbox deletes the PUBLISHED outbox rows created before the cutoff and returns how many
	// it removed; PENDING rows are never deleted.
	PruneOutbox(ctx context.Context, before time.Time) (int64, error)
}

// ProductDirectory is the secondary port to Product Inventory: what a termination needs to know of a
// product before it is accepted (who owns it, what it was sold as, whether it is still alive).
type ProductDirectory interface {
	// Product returns the product, domain.ErrProductNotFound when Product Inventory has none with the id.
	Product(ctx context.Context, id string) (domain.OwnedProduct, error)
}

// CustomerEraser erases one customer from the service's data (docs/architecture/PERSONAL_DATA.md
// s.4): it anonymises the customer's product orders (legal records, kept for their period), redacts
// the audit copies, scrubs the outbox rows that name the customer, writes the tombstone and queues the
// confirmation, all in one transaction. It is idempotent: a customer already erased, or unknown, is a
// success. An error is a storage failure and is retried.
type CustomerEraser interface {
	EraseCustomer(ctx context.Context, customerID string) error
}

// OrderUseCase is the primary port.
type OrderUseCase interface {
	// CreateOrder handles cmd.order.management.create: it stores the order and queues
	// evt.order.management.created {sagaId, orderId, customerId}.
	CreateOrder(ctx context.Context, cmd domain.CreateCommand) error
	// HoldOrder handles cmd.order.management.hold: it stores the order in state held (idempotent
	// per sagaId, like CreateOrder) and queues evt.order.management.held {sagaId, orderId, customerId, reasons}.
	HoldOrder(ctx context.Context, cmd domain.HoldCommand) error
	// ReviewOrder handles cmd.order.management.review: it approves (held -> inProgress) or rejects
	// (held -> rejected) the order idempotently and queues evt.order.management.reviewed
	// {sagaId, orderId, customerId, decision, result, reason?}. An unknown order is domain.ErrNotFound.
	ReviewOrder(ctx context.Context, cmd domain.ReviewCommand) error
	// CancelOrder handles cmd.order.management.cancel: it cancels the order idempotently and
	// queues evt.order.management.cancelled {sagaId, orderId, customerId, result}.
	CancelOrder(ctx context.Context, cmd domain.CancelCommand) error
	// RequestCancel handles the TMF622 cancelProductOrder: it cancels a completed order whose
	// service order is not completed (domain.RequestCancel), idempotently, and queues
	// evt.order.management.cancelled {sagaId, orderId, customerId, result[, reason]} with the order's
	// own saga. It returns the result (domain.CancelResultCancelled or CancelResultAlreadyCancelled);
	// an unknown order (or an id that is no UUID) is domain.ErrNotFound and one the cancel does not
	// apply to domain.ErrNotCancellable.
	RequestCancel(ctx context.Context, req domain.CancelRequest) (string, error)
	// CompleteOrder handles evt.order.saga.status.changed with status COMPLETED: it completes the
	// order idempotently and queues evt.order.management.completed {sagaId, orderId, cartId,
	// customerId, items}. An unknown order is domain.ErrNotFound.
	CompleteOrder(ctx context.Context, cmd domain.CompleteCommand) error
	// RecordFulfilment handles evt.service.order.state.changed: it records the service order's state
	// on the product order (idempotent on service order id and state, older states ignored) and
	// queues evt.order.management.fulfilment.changed when it moved. An unknown order is
	// domain.ErrNotFound, an event that can never be processed domain.ErrInvalidCommand.
	RecordFulfilment(ctx context.Context, cmd domain.FulfilmentCommand) error
	// RecordInstallation handles evt.workorder.completed: it records the completed visit on the
	// product order the work order names (idempotent on the work order id, the first visit stands)
	// and queues evt.order.management.installation.completed when it was recorded. A work order of
	// no product order is ignored (nil). An unknown order is domain.ErrNotFound, an event that can
	// never be processed domain.ErrInvalidCommand.
	RecordInstallation(ctx context.Context, cmd domain.InstallationCommand) error
	// TerminateProducts handles the TMF622 order whose items have action delete: it checks that every
	// product exists and belongs to the caller (req.OwnerID; empty for an operator), stores the
	// termination order and queues evt.order.management.termination.requested. Errors:
	// domain.ErrInvalidRequest, domain.ErrProductNotFound (also another customer's product),
	// domain.ErrNotTerminable, domain.ErrTerminationUnavailable (no product inventory configured).
	TerminateProducts(ctx context.Context, req domain.TerminationRequest) (domain.ProductOrder, error)
	GetOrder(ctx context.Context, id string) (domain.ProductOrder, error)
	// ListOrders returns the orders the filter selects (domain.ErrInvalidRequest for a filter that
	// names an unknown kind or fulfilment state), newest first.
	ListOrders(ctx context.Context, filter domain.OrderFilter, offset, limit int) ([]domain.ProductOrder, error)
}
