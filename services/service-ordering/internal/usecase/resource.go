package usecase

import (
	"context"
	"errors"
	"log/slog"

	"tmf/services/service-ordering/internal/core/domain"
)

// startFulfilment runs in the transaction that stored a new order. When the order has resource
// facing items that need resources it records one request per item, queues cmd.resource.order.create
// for each and moves the order to inProgress (announced like any state change): the resource orders
// are what is being done. An order without such items stays acknowledged until a component takes it.
//
// The commands go through the outbox, in the transaction of the order, so an order is never
// inProgress without its commands and a command is never sent for an order that was not stored.
// The idempotency key of each is its externalId (domain.ResourceExternalID).
func (s *Service) startFulfilment(ctx context.Context, order domain.Order) (domain.Order, error) {
	reqs := domain.PlanResourceRequests(order, s.now())
	if len(reqs) == 0 {
		return order, nil
	}
	if err := s.repo.CreateRequests(ctx, reqs); err != nil {
		return domain.Order{}, err
	}
	// A new order is acknowledged, which allows inProgress: the move cannot fail.
	_, _ = order.Transition(domain.StateInProgress, "", s.now())
	if err := s.repo.SaveTransition(ctx, order); err != nil {
		return domain.Order{}, err
	}
	if err := s.pub.PublishStateChanged(ctx, order, domain.StateAcknowledged); err != nil {
		return domain.Order{}, err
	}
	for _, r := range reqs {
		if err := s.pub.PublishResourceCreate(ctx, r); err != nil {
			return domain.Order{}, err
		}
	}
	return order, nil
}

// releaseResources asks Resource Allocation to take back what the order's resource orders hold,
// after the order failed or was cancelled: every request that is requested (its order may complete
// any moment, the cancel queues behind its create) or completed becomes released and gets a
// cmd.resource.order.cancel. A failed or already released request holds nothing. Runs in the
// transaction of the state change.
func (s *Service) releaseResources(ctx context.Context, serviceOrderID, reason string) error {
	reqs, err := s.repo.ListRequests(ctx, serviceOrderID)
	if err != nil {
		return err
	}
	for _, r := range reqs {
		if r.State != domain.RequestRequested && r.State != domain.RequestCompleted {
			continue
		}
		r.State, r.UpdatedAt = domain.RequestReleased, s.now()
		if err := s.repo.SaveRequest(ctx, r); err != nil {
			return err
		}
		if err := s.pub.PublishResourceCancel(ctx, r, reason); err != nil {
			return err
		}
	}
	return nil
}

// ApplyResourceAnswer applies the answer of a resource order to the service order that asked for
// it, in one transaction under the service order's row lock (so the answers of its several
// resource orders, and a REST state change, take turns):
//
//   - completed: the request is completed; when every request of the order is, the order stays
//     inProgress and asks Service Activation to configure and test each RFS item
//     (startActivation, activation.go): only the activation results complete the order.
//   - failed: the request is failed and the order fails with the reason, which releases every
//     other request (releaseResources).
//   - An answer of an order this service did not ask for (Resource Allocation serves REST callers
//     too) is ignored. A redelivery changes nothing. A completed answer for a request that was
//     released meanwhile (the order failed or was cancelled while the resources were being
//     allocated) asks again for them back: the resource order exists and holds them.
func (s *Service) ApplyResourceAnswer(ctx context.Context, a domain.ResourceAnswer) error {
	if err := a.Validate(); err != nil {
		return err
	}
	return s.tm.Run(ctx, func(ctx context.Context) error {
		known, err := s.repo.FindRequest(ctx, a.ExternalID)
		if errors.Is(err, domain.ErrNotFound) {
			slog.DebugContext(ctx, "resource order answer for an order this service did not request", "externalId", a.ExternalID)
			return nil
		}
		if err != nil {
			return err
		}
		order, err := s.repo.FindOrder(ctx, domain.OrderRef{ID: known.ServiceOrderID}, true)
		if err != nil {
			return err
		}
		reqs, err := s.repo.ListRequests(ctx, order.ID)
		if err != nil {
			return err
		}
		// The request was found above and requests are never deleted: it is in the list.
		var req *domain.ResourceRequest
		for i := range reqs {
			if reqs[i].ExternalID == a.ExternalID {
				req = &reqs[i]
			}
		}
		if a.State == domain.RequestCompleted {
			return s.applyCompleted(ctx, order, reqs, req)
		}
		return s.applyFailed(ctx, order, req, a)
	})
}

func (s *Service) applyCompleted(ctx context.Context, order domain.Order, reqs []domain.ResourceRequest, req *domain.ResourceRequest) error {
	switch req.State {
	case domain.RequestReleased:
		slog.WarnContext(ctx, "resource order completed after its service order released it, releasing again",
			"serviceOrderId", order.ID, "externalId", req.ExternalID, "serviceOrderState", order.State)
		return s.pub.PublishResourceCancel(ctx, *req, "the service order is "+order.State)
	case domain.RequestFailed:
		slog.ErrorContext(ctx, "resource order answered failed and then completed, ignored",
			"serviceOrderId", order.ID, "externalId", req.ExternalID)
		return nil
	case domain.RequestCompleted:
		return nil
	}
	req.State, req.UpdatedAt = domain.RequestCompleted, s.now()
	if err := s.repo.SaveRequest(ctx, *req); err != nil {
		return err
	}
	slog.InfoContext(ctx, "resources allocated", "serviceOrderId", order.ID, "externalId", req.ExternalID, "itemId", req.ItemID)
	for _, r := range reqs {
		if r.State != domain.RequestCompleted {
			return nil
		}
	}
	return s.startActivation(ctx, order)
}

func (s *Service) applyFailed(ctx context.Context, order domain.Order, req *domain.ResourceRequest, a domain.ResourceAnswer) error {
	switch req.State {
	case domain.RequestFailed, domain.RequestReleased:
		return nil
	case domain.RequestCompleted:
		slog.ErrorContext(ctx, "resource order answered completed and then failed, ignored",
			"serviceOrderId", order.ID, "externalId", req.ExternalID)
		return nil
	}
	req.State, req.Reason, req.UpdatedAt = domain.RequestFailed, a.Reason, s.now()
	if err := s.repo.SaveRequest(ctx, *req); err != nil {
		return err
	}
	slog.WarnContext(ctx, "resource allocation failed", "serviceOrderId", order.ID, "externalId", req.ExternalID, "reason", a.Reason)
	return s.move(ctx, order, domain.StateFailed, a.FailureReason())
}

// move takes the locked order to the state to unless it has left inProgress already (a REST
// cancel or failure got there first: its releases were queued with it), announces it and, for a
// failure, gives back the work of the other requests (giveBack).
func (s *Service) move(ctx context.Context, order domain.Order, to, reason string) error {
	if order.State != domain.StateInProgress {
		return nil
	}
	_, _ = order.Transition(to, reason, s.now())
	if err := s.repo.SaveTransition(ctx, order); err != nil {
		return err
	}
	if err := s.pub.PublishStateChanged(ctx, order, domain.StateInProgress); err != nil {
		return err
	}
	slog.InfoContext(ctx, "service order state changed", "serviceOrderId", order.ID, "externalId", order.ExternalID,
		"from", domain.StateInProgress, "to", order.State)
	if to == domain.StateFailed {
		return s.giveBack(ctx, order, reason)
	}
	return nil
}

// giveBack undoes what a failed or cancelled order still has under way: its resources are released
// and its activations that wait for a result are cancelled, so a result that arrives later is ignored.
// An order that waited for its installation has every activation completed: their configuration is
// taken down (takeDownActivated).
func (s *Service) giveBack(ctx context.Context, order domain.Order, reason string) error {
	if err := s.releaseResources(ctx, order.ID, reason); err != nil {
		return err
	}
	if err := s.cancelActivations(ctx, order.ID); err != nil {
		return err
	}
	if order.AwaitingInstallationSince != nil {
		return s.takeDownActivated(ctx, order)
	}
	return nil
}
