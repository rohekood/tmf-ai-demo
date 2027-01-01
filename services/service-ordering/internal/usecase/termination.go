package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"tmf/services/service-ordering/internal/core/domain"
)

// ReasonProductTerminated is the reason sent with the release of the resources of a terminated service.
const ReasonProductTerminated = "the product was terminated"

// termTarget is what a delete item takes down: the item of the service order that sold the service,
// and what that order holds for it.
type termTarget struct {
	item domain.OrderItem
	// act is the item's activation, set only when it was completed (the configuration is on the network).
	act *domain.Activation
	// request is the item's resource order, set only when it is completed (the resources are held).
	request *domain.ResourceRequest
}

// resolveTargets finds, for every delete item of the order, what it terminates. failure is not
// empty when the order cannot be carried out, and says why: the service order of the product, or its
// item, does not exist, it is not at the end of its fulfilment, or it is of another specification
// than the delete item names. An item whose service order failed or was cancelled has nothing to
// take down (its resources were released and its activations cancelled when it ended) and is skipped.
func (s *Service) resolveTargets(ctx context.Context, order domain.Order) (targets []termTarget, failure string, err error) {
	for _, it := range order.Items {
		t := it.Terminates
		original, err := s.repo.FindOrder(ctx, domain.OrderRef{ExternalID: t.OrderID}, false)
		if errors.Is(err, domain.ErrNotFound) {
			return nil, fmt.Sprintf("the service order of product order %s does not exist", t.OrderID), nil
		}
		if err != nil {
			return nil, "", err
		}
		original, err = s.liveFulfilment(ctx, original)
		if err != nil {
			return nil, "", err
		}
		switch original.State {
		case domain.StateFailed, domain.StateCancelled:
			continue
		case domain.StateCompleted:
		case domain.StateAcknowledged:
			// With fulfilment on, an order that is still acknowledged and has no resource request was never
			// started because no item needs a pool resource: nothing was allocated or configured for it,
			// so there is nothing to take down (and it is not at the end of its fulfilment, as it never
			// will be).
			reqs, err := s.repo.ListRequests(ctx, original.ID)
			if err != nil {
				return nil, "", err
			}
			if len(reqs) > 0 {
				return nil, fmt.Sprintf("the service order of product order %s is %s, not at the end of its fulfilment", t.OrderID, original.State), nil
			}
			continue
		default:
			return nil, fmt.Sprintf("the service order of product order %s is %s, not at the end of its fulfilment", t.OrderID, original.State), nil
		}
		target, ok := termTarget{}, false
		for _, oi := range original.Items {
			if oi.ID == t.ItemID {
				target, ok = termTarget{item: oi}, true
			}
		}
		if !ok || target.item.SpecificationID != it.SpecificationID {
			return nil, fmt.Sprintf("the service order of product order %s has no item %s of specification %s", t.OrderID, t.ItemID, it.SpecificationID), nil
		}
		reqs, err := s.repo.ListRequests(ctx, original.ID)
		if err != nil {
			return nil, "", err
		}
		for i := range reqs {
			if reqs[i].ItemID == t.ItemID && reqs[i].State == domain.RequestCompleted {
				target.request = &reqs[i]
			}
		}
		acts, err := s.repo.ListActivations(ctx, original.ID)
		if err != nil {
			return nil, "", err
		}
		for i := range acts {
			if acts[i].ItemID == t.ItemID && acts[i].State == domain.ActivationCompleted {
				target.act = &acts[i]
			}
		}
		targets = append(targets, termTarget{item: it, act: target.act, request: target.request})
	}
	return targets, "", nil
}

// liveFulfilment is the service order that holds the services of the product order the order
// named by externalId sold. That is the order itself, unless it failed: a failed order is final, but
// Assurance's retry of it (domain.RetryExternalID, same orderId) is another order that may have
// completed and created the services. For a failed order it returns the order of the product order
// that did not fail or get cancelled and that wins preferredOver (the retry, completed or still
// running); with none it returns the failed order itself, which has nothing to take down. The
// choice does not depend on the order ListOrders answers in, which ties at created_at break by a
// random id.
func (s *Service) liveFulfilment(ctx context.Context, original domain.Order) (domain.Order, error) {
	if original.State != domain.StateFailed {
		return original, nil
	}
	orders, _, err := s.repo.ListOrders(ctx, domain.OrderFilter{OrderID: original.ProductOrderID(), Limit: maxRetriesListed})
	if err != nil {
		return domain.Order{}, err
	}
	live, found := original, false
	for _, o := range orders {
		if o.State == domain.StateFailed || o.State == domain.StateCancelled {
			continue
		}
		if !found || preferredOver(o, live) {
			live, found = o, true
		}
	}
	return live, nil
}

// preferredOver reports whether the order a is the termination target rather than b, two orders of
// one product order that neither failed nor were cancelled: the newer one (a second ticket's retry is
// a deliberate, later act); at the same instant the completed one, which holds the services, over one
// still running, which would only fail the termination; and then the greater externalId, which is
// unique and carries the ticket id, so the result is the same whatever order the orders come in.
func preferredOver(a, b domain.Order) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.After(b.CreatedAt)
	}
	if ac, bc := a.State == domain.StateCompleted, b.State == domain.StateCompleted; ac != bc {
		return ac
	}
	return a.ExternalID > b.ExternalID
}

// startTermination runs in the transaction that stored a new order of delete items. Each delete
// item names the service item it takes down: one that was activated is deactivated (a
// cmd.service.deactivation.create to Service Activation, stored beside the activations and keyed
// <service order id>:<item id>), and once every deactivation is completed the resources the
// services held are released (releaseTargets) and the order completes (ApplyActivationResult). An
// order with nothing to deactivate releases at once and completes. An order that cannot be carried
// out fails with the reason: it is recorded as fallout, and nothing was undone.
func (s *Service) startTermination(ctx context.Context, order domain.Order) (domain.Order, error) {
	targets, failure, err := s.resolveTargets(ctx, order)
	if err != nil {
		return domain.Order{}, err
	}
	if failure != "" {
		// A new order is acknowledged, which allows failed: the move cannot be refused.
		_, _ = order.Transition(domain.StateFailed, failure, s.now())
		if err := s.repo.SaveTransition(ctx, order); err != nil {
			return domain.Order{}, err
		}
		slog.WarnContext(ctx, "termination service order failed at creation", "serviceOrderId", order.ID, "externalId", order.ExternalID, "reason", failure)
		return order, s.pub.PublishStateChanged(ctx, order, domain.StateAcknowledged)
	}
	var acts []domain.Activation
	for _, t := range targets {
		if t.act != nil {
			acts = append(acts, domain.PlanDeactivation(order, t.item, *t.act, s.now()))
		}
	}
	_, _ = order.Transition(domain.StateInProgress, "", s.now())
	if err := s.repo.SaveTransition(ctx, order); err != nil {
		return domain.Order{}, err
	}
	if err := s.pub.PublishStateChanged(ctx, order, domain.StateAcknowledged); err != nil {
		return domain.Order{}, err
	}
	if len(acts) > 0 {
		if err := s.repo.CreateActivations(ctx, acts); err != nil {
			return domain.Order{}, err
		}
		for _, a := range acts {
			if err := s.pub.PublishDeactivationCreate(ctx, a); err != nil {
				return domain.Order{}, err
			}
		}
		slog.InfoContext(ctx, "termination started, deactivation requested", "serviceOrderId", order.ID, "externalId", order.ExternalID, "deactivations", len(acts))
		return order, nil
	}
	if err := s.completeTermination(ctx, &order); err != nil {
		return domain.Order{}, err
	}
	return order, nil
}

// completeTermination releases the resources of the terminated services and completes the order.
func (s *Service) completeTermination(ctx context.Context, order *domain.Order) error {
	if err := s.releaseTargets(ctx, *order); err != nil {
		return err
	}
	_, _ = order.Transition(domain.StateCompleted, "", s.now())
	if err := s.repo.SaveTransition(ctx, *order); err != nil {
		return err
	}
	slog.InfoContext(ctx, "termination service order completed", "serviceOrderId", order.ID, "externalId", order.ExternalID)
	return s.pub.PublishStateChanged(ctx, *order, domain.StateInProgress)
}

// releaseTargets asks Resource Allocation to take back what the terminated services hold: the
// resource order of each targeted item that is completed becomes released and gets a
// cmd.resource.order.cancel. Runs in the transaction of the last deactivation's result, under the
// order's row lock; the original order is final, so nothing else changes its requests.
func (s *Service) releaseTargets(ctx context.Context, order domain.Order) error {
	targets, _, err := s.resolveTargets(ctx, order)
	if err != nil {
		return err
	}
	for _, t := range targets {
		if t.request == nil {
			continue
		}
		r := *t.request
		r.State, r.UpdatedAt = domain.RequestReleased, s.now()
		if err := s.repo.SaveRequest(ctx, r); err != nil {
			return err
		}
		if err := s.pub.PublishResourceCancel(ctx, r, ReasonProductTerminated); err != nil {
			return err
		}
	}
	return nil
}
