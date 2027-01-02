package usecase

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"tmf/services/service-ordering/internal/core/domain"
)

// awaitInstallation marks the order, whose activations all passed, as waiting for the installation
// visit of its product order (the timeout of ExpireAwaitingInstallation counts from now). It stays
// inProgress; RecordInstallation completes it. Runs in the transaction of the last activation
// result, under the order's row lock (an activation still requested means the order is inProgress).
func (s *Service) awaitInstallation(ctx context.Context, order domain.Order) error {
	if err := s.repo.MarkAwaitingInstallation(ctx, order.ID, s.now()); err != nil {
		return err
	}
	slog.InfoContext(ctx, "service activated, waiting for the installation visit", "serviceOrderId", order.ID,
		"externalId", order.ExternalID, "orderId", order.ProductOrderID())
	return nil
}

// RecordInstallation applies evt.order.management.installation.completed. The installation is stored
// per product order, whether or not a service order of it exists yet, so it does not matter whether
// the visit or the last activation result comes first: the activation result finds the stored
// installation, and a stored installation finds the order waiting for it. Everything runs in one
// transaction under the row locks of the product order's service orders, so the two arrivals, the
// timeout and a cancel take turns and the order completes once.
//
//   - An inProgress order that waits for its installation (every activation passed) completes.
//   - An inProgress order that is still activating, or that needs no installation, is not moved: the
//     visit is recorded and the order completes as before.
//   - The visit of a cancelled order is only logged (Warn, for an operator to reconcile); a completed
//     or failed order is left as it is.
func (s *Service) RecordInstallation(ctx context.Context, cmd domain.InstallationCommand) error {
	if err := cmd.Validate(); err != nil {
		return err
	}
	return s.tm.Run(ctx, func(ctx context.Context) error {
		inserted, err := s.repo.RecordInstallation(ctx, domain.NewInstallation(cmd, s.now()))
		if err != nil {
			return err
		}
		orders, err := s.repo.LockOrdersOfProduct(ctx, cmd.OrderID)
		if err != nil {
			return err
		}
		slog.InfoContext(ctx, "installation visit recorded", "orderId", cmd.OrderID, "workOrderId", cmd.WorkOrderID,
			"first", inserted, "serviceOrders", len(orders))
		for _, o := range orders {
			switch {
			case o.State == domain.StateCancelled:
				slog.WarnContext(ctx, "installation visit of a cancelled service order, only logged",
					"orderId", cmd.OrderID, "serviceOrderId", o.ID, "workOrderId", cmd.WorkOrderID)
			case o.State == domain.StateInProgress && o.AwaitingInstallationSince != nil:
				if err := s.move(ctx, o, domain.StateCompleted, ""); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// ExpireAwaitingInstallation fails every order that has waited for its installation visit for longer
// than timeout (from the moment its last activation passed): the customer never booked, or the visit
// never happened. The fulfilment timeout does not apply to it, it waits on a person, not a system.
// Like ExpireStale, each order is locked SKIP LOCKED and re-checked, so the visit being recorded, a
// cancel and a second replica win over the monitor. The failure releases the resources and takes the
// configuration of the activated services down (takeDownActivated), and is announced like any
// failed order (an Assurance ticket, fallout in Order Management).
func (s *Service) ExpireAwaitingInstallation(ctx context.Context, timeout time.Duration) (int, error) {
	cutoff := s.now().Add(-timeout)
	ids, err := s.repo.ListAwaitingInstallationSince(ctx, cutoff, expireBatch)
	if err != nil {
		return 0, err
	}
	expired := 0
	var firstErr error
	for _, id := range ids {
		done, err := s.expireAwaitingInstallation(ctx, id, cutoff, timeout)
		if err != nil {
			slog.ErrorContext(ctx, "failed to time out a service order waiting for its installation", "serviceOrderId", id, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if done {
			expired++
		}
	}
	return expired, firstErr
}

func (s *Service) expireAwaitingInstallation(ctx context.Context, id string, cutoff time.Time, timeout time.Duration) (bool, error) {
	done := false
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		order, err := s.repo.LockAwaitingInstallationSince(ctx, id, cutoff)
		if errors.Is(err, domain.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		reason := fmt.Sprintf("fulfilment timed out: no installation visit was completed within %s", timeout)
		if err := s.move(ctx, order, domain.StateFailed, reason); err != nil {
			return err
		}
		slog.WarnContext(ctx, "service order timed out waiting for its installation visit",
			"serviceOrderId", order.ID, "externalId", order.ExternalID, "timeout", timeout.String())
		done = true
		return nil
	})
	return done, err
}

// takeDownActivated asks Service Activation to take down the configuration of every activation of
// the order (all completed: it waited for its installation), for an order that fails or is cancelled while it waits for its
// installation: its services are configured on the network although the order will not complete. Each
// is a compensating deactivation recorded and tracked like a late activation's (compensationResult).
func (s *Service) takeDownActivated(ctx context.Context, order domain.Order) error {
	acts, err := s.repo.ListActivations(ctx, order.ID)
	if err != nil {
		return err
	}
	for _, a := range acts {
		// An order waits only once every activation completed, and none changes afterwards.
		c := domain.NewCompensation(a, s.now())
		inserted, err := s.repo.CreateCompensation(ctx, c)
		if err != nil {
			return err
		}
		if !inserted {
			continue
		}
		slog.WarnContext(ctx, "service order ended while waiting for its installation, its configuration is taken down",
			"serviceOrderId", order.ID, "externalId", a.ExternalID, "serviceOrderState", order.State, "deactivationExternalId", c.ExternalID)
		if err := s.pub.PublishDeactivationCreate(ctx, domain.PlanCompensation(a, s.now())); err != nil {
			return err
		}
	}
	return nil
}
