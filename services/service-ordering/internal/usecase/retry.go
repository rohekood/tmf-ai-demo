package usecase

import (
	"context"
	"errors"
	"log/slog"

	"tmf/services/service-ordering/internal/core/domain"
)

// RetryFailedOrder places a new service order for the product order of a failed one, when the
// operator resolved its fallout ticket with resolutionCode retry. The new order has the items of the
// failed one and the externalId <productOrderId>:retry:<ticketId> (domain.RetryExternalID), because a
// failed order is final and the external id is unique; deriving it from the ticket makes the retry
// idempotent per ticket: a redelivery, or two deliveries at once, finds the order CreateOrder stored
// (its unique external id and the advisory lock on it) and announces nothing again.
//
// Everything runs in one transaction under the product order's advisory lock, the one the cancel of
// the product order takes, so a retry does not start for a product order that is being cancelled: a
// cancel that came first is recorded (CancelForProductOrder), and the retry places nothing. An order
// that did not fail (it cannot be told that by a ticket only: a manual ticket names any order) is
// left alone, and an order this service does not know is domain.ErrNotFound.
func (s *Service) RetryFailedOrder(ctx context.Context, cmd domain.RetryCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	return s.tm.Run(ctx, func(ctx context.Context) error {
		failed, err := s.repo.FindOrder(ctx, domain.OrderRef{ID: cmd.ServiceOrderID}, false)
		if err != nil {
			return err
		}
		if failed.State != domain.StateFailed {
			slog.WarnContext(ctx, "fallout ticket resolved for a service order that did not fail, nothing retried",
				"ticketId", cmd.TicketID, "serviceOrderId", failed.ID, "state", failed.State)
			return nil
		}
		productOrderID := failed.ProductOrderID()
		if err := s.repo.LockExternalID(ctx, productOrderID); err != nil {
			return err
		}
		cancelled, err := s.repo.ProductCancelled(ctx, productOrderID)
		if err != nil {
			return err
		}
		if cancelled {
			slog.InfoContext(ctx, "product order cancelled, failed service order not retried",
				"ticketId", cmd.TicketID, "orderId", productOrderID, "serviceOrderId", failed.ID)
			return nil
		}
		request := failed.RetryRequest(cmd.TicketID)
		if live, err := s.liveOrderOf(ctx, productOrderID, request.ExternalID); err != nil {
			return err
		} else if live != nil {
			slog.WarnContext(ctx, "product order already has a live service order, failed service order not retried again",
				"ticketId", cmd.TicketID, "orderId", productOrderID, "failedServiceOrderId", failed.ID,
				"liveServiceOrderId", live.ID, "liveState", live.State)
			return nil
		}
		retry, created, err := s.CreateOrder(ctx, request)
		if err != nil {
			return err
		}
		if created {
			slog.InfoContext(ctx, "failed service order retried", "ticketId", cmd.TicketID, "orderId", productOrderID,
				"failedServiceOrderId", failed.ID, "serviceOrderId", retry.ID)
		}
		return nil
	})
}

// liveOrderOf returns an order of the product order, other than the one stored under
// exceptExternalID (the retry being placed, whose redelivery must find it), that neither failed nor was
// cancelled: it holds, or is about to create, the services of the product. nil when there is none.
// A product order item is one service (TMF641 serviceOrderItem, TMF638 holds the one current
// instance), so a second retry beside a live order would create a second service of the same item
// (and allocate its resources twice): the ticket is resolved, nothing is placed.
func (s *Service) liveOrderOf(ctx context.Context, productOrderID, exceptExternalID string) (*domain.Order, error) {
	orders, _, err := s.repo.ListOrders(ctx, domain.OrderFilter{OrderID: productOrderID, Limit: maxRetriesListed})
	if err != nil {
		return nil, err
	}
	for _, o := range orders {
		if o.ExternalID != exceptExternalID && o.State != domain.StateFailed && o.State != domain.StateCancelled {
			return &o, nil
		}
	}
	return nil, nil
}

// maxRetriesListed bounds the orders of one product order the cancel looks at: the order, and a
// retry per resolved fallout ticket (far fewer than this).
const maxRetriesListed = 100

// cancelRetries cancels the retries of the product order's failed order that are still live: the
// order with the product order's externalId is final (failed), but a retry (another externalId, the
// same orderId) may be in progress. A final retry stays as it is.
func (s *Service) cancelRetries(ctx context.Context, productOrderID string) error {
	orders, _, err := s.repo.ListOrders(ctx, domain.OrderFilter{OrderID: productOrderID, Limit: maxRetriesListed})
	if err != nil {
		return err
	}
	for _, o := range orders {
		if o.ExternalID == productOrderID {
			continue
		}
		_, err := s.Transition(ctx, domain.TransitionRequest{
			Order: domain.OrderRef{ID: o.ID}, To: domain.StateCancelled, Reason: domain.CancellationReasonProductOrder,
		})
		if err != nil && !errors.Is(err, domain.ErrInvalidTransition) {
			return err
		}
	}
	return nil
}
