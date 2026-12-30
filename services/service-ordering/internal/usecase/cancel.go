package usecase

import (
	"context"
	"errors"
	"log/slog"

	"tmf/services/service-ordering/internal/core/domain"
)

// CancelledButFinalMessage is the Warn log of a product order cancelled while its service order is
// already final (completed or failed): the two orders disagree, and an operator finds the case by
// this message (fields orderId, serviceOrderId, state). Documented in docs/ARCHITECTURE.md s.9.
const CancelledButFinalMessage = "product order cancelled but its service order is final and stays"

// CancelForProductOrder cancels the service order whose externalId is the id of the cancelled
// product order, through Transition: under the order's row lock, so it takes turns with a resource
// answer, the fulfilment timeout and a REST cancel, and with the same release of the resources
// (cmd.resource.order.cancel per requested or completed request, in the same transaction).
//
// It is idempotent: an order that is cancelled already is not changed or announced again, and one
// that is completed or failed is final and left alone (a completed service order is not undone by a
// product order cancel: that is a return or a delete, a later slice).
//
// A cancel can overtake the create: a product order is cancelled after evt.order.management.completed
// and before order decomposition's cmd.service.order.create is handled. An id no service order has
// yet is therefore recorded (RecordProductCancel) in the same transaction, and CreateOrder
// cancels the order it then stores. The external id's advisory lock makes the lookup and the record
// atomic against a create in another transaction, which has no row to wait on. The retries of a
// failed order (retry.go) are cancelled with it, and the cancel is recorded for a final order too, so
// a fallout ticket resolved after the cancel retries nothing.
func (s *Service) CancelForProductOrder(ctx context.Context, productOrderID string) error {
	req := domain.TransitionRequest{
		Order: domain.OrderRef{ExternalID: productOrderID}, To: domain.StateCancelled, Reason: domain.CancellationReasonProductOrder,
	}
	if err := req.Validate(); err != nil {
		return err
	}
	return s.tm.Run(ctx, func(ctx context.Context) error {
		if err := s.repo.LockExternalID(ctx, productOrderID); err != nil {
			return err
		}
		_, err := s.Transition(ctx, req)
		switch {
		case errors.Is(err, domain.ErrNotFound):
			slog.InfoContext(ctx, "product order cancelled before its service order exists, recorded for the create", "orderId", productOrderID)
			return s.repo.RecordProductCancel(ctx, productOrderID, s.now())
		case errors.Is(err, domain.ErrInvalidTransition):
			// The order is final, so it has not moved since Transition read it under the lock held here.
			final, findErr := s.repo.FindOrder(ctx, domain.OrderRef{ExternalID: productOrderID}, false)
			if findErr != nil {
				return findErr
			}
			slog.WarnContext(ctx, CancelledButFinalMessage, "orderId", productOrderID, "serviceOrderId", final.ID, "state", final.State)
			// A retry of a failed order is live although the order itself is final, and none is placed
			// for a cancelled product order: the cancel is recorded for it (a ticket resolved later).
			if err := s.repo.RecordProductCancel(ctx, productOrderID, s.now()); err != nil {
				return err
			}
			return s.cancelRetries(ctx, productOrderID)
		}
		return err
	})
}
