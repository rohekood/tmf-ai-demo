package usecase

import (
	"context"
	"errors"
	"log/slog"

	"tmf/services/service-ordering/internal/core/domain"
)

// CancelForProductOrder cancels the service order whose externalId is the id of the cancelled
// product order, through Transition: under the order's row lock, so it takes turns with a resource
// answer, the fulfilment timeout and a REST cancel, and with the same release of the resources
// (cmd.resource.order.cancel per requested or completed request, in the same transaction).
//
// It is idempotent: an order that is cancelled already is not changed or announced again, one that
// is completed or failed is final and left alone (a completed service order is not undone by a
// product order cancel: that is a return or a delete, a later slice), and an id no service order
// has (the product order was never decomposed, or is not ours) is ignored.
func (s *Service) CancelForProductOrder(ctx context.Context, productOrderID string) error {
	_, err := s.Transition(ctx, domain.TransitionRequest{
		Order: domain.OrderRef{ExternalID: productOrderID}, To: domain.StateCancelled, Reason: domain.CancellationReasonProductOrder,
	})
	switch {
	case errors.Is(err, domain.ErrNotFound):
		slog.DebugContext(ctx, "product order cancelled, no service order for it", "orderId", productOrderID)
		return nil
	case errors.Is(err, domain.ErrInvalidTransition):
		slog.InfoContext(ctx, "product order cancelled, its service order is final and stays", "orderId", productOrderID, "reason", err.Error())
		return nil
	}
	return err
}
