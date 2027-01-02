package usecase

import (
	"context"
	"errors"
	"log/slog"

	"tmf/services/service-ordering/internal/core/domain"
)

// startActivation runs in the transaction of the last resource order's answer, under the order's
// row lock. The resources are allocated, but the service is not working until it is configured on
// the network and tested: it records one activation per resource facing item and queues
// cmd.service.activation.create for each (through the outbox, keyed <service order id>:<item id>).
// The order stays inProgress; its completion is ApplyActivationResult's (and, for an order that
// needs an installation visit, RecordInstallation's).
func (s *Service) startActivation(ctx context.Context, order domain.Order) error {
	if order.State != domain.StateInProgress {
		return nil
	}
	// The caller completed a resource request of this order, so an item needing resources, which is
	// resource facing, exists: the plan is never empty.
	acts := domain.PlanActivations(order, s.now())
	if err := s.repo.CreateActivations(ctx, acts); err != nil {
		return err
	}
	for _, a := range acts {
		if err := s.pub.PublishActivationCreate(ctx, a); err != nil {
			return err
		}
	}
	slog.InfoContext(ctx, "resources allocated, activation requested", "serviceOrderId", order.ID, "externalId", order.ExternalID, "activations", len(acts))
	return nil
}

// cancelActivations marks every activation of the order that still waits for a result cancelled,
// after the order failed, timed out or was cancelled: Service Activation has no cancel command, so
// its result is simply ignored when it arrives. Runs in the transaction of the state change.
func (s *Service) cancelActivations(ctx context.Context, serviceOrderID string) error {
	acts, err := s.repo.ListActivations(ctx, serviceOrderID)
	if err != nil {
		return err
	}
	for _, a := range acts {
		if a.State != domain.ActivationRequested {
			continue
		}
		a.State, a.UpdatedAt = domain.ActivationCancelled, s.now()
		if err := s.repo.SaveActivation(ctx, a); err != nil {
			return err
		}
	}
	return nil
}

// ApplyActivationResult applies the result of an activation to the service order that asked for
// it, in one transaction under the service order's row lock (so the results of its several
// activations, a resource answer, the fulfilment timeout and a cancel take turns):
//
//   - completed: the activation is completed; when every activation of the order is, the order completes,
//     unless it needs an installation (InstallationRequired) that is not recorded yet: it then waits
//     for it (installation.go).
//   - failed: the activation is failed and the order fails with the reason (a failed service order
//     opens an Assurance ticket and is recorded as fallout by Order Management), which releases its
//     resources and cancels the other activations.
//   - A result of an activation this service did not ask for is ignored, as is a redelivery. A
//     result for an activation that was cancelled meanwhile (the order failed, timed out or was
//     cancelled) does not move the order; a completed one leaves its configuration on the network,
//     so a compensating deactivation is requested (cmd.service.deactivation.create, keyed
//     domain.CompensationExternalID, recorded as a domain.Compensation so only an id this service
//     issued is taken for one); the result of that one is compensationResult's.
func (s *Service) ApplyActivationResult(ctx context.Context, r domain.ActivationResult) error {
	if err := r.Validate(); err != nil {
		return err
	}
	return s.tm.Run(ctx, func(ctx context.Context) error {
		known, err := s.repo.FindActivation(ctx, r.ExternalID)
		if errors.Is(err, domain.ErrNotFound) {
			return s.compensationResult(ctx, r)
		}
		if err != nil {
			return err
		}
		order, err := s.repo.FindOrder(ctx, domain.OrderRef{ID: known.ServiceOrderID}, true)
		if err != nil {
			return err
		}
		acts, err := s.repo.ListActivations(ctx, order.ID)
		if err != nil {
			return err
		}
		// The activation was found above and is never deleted: it is in the list.
		var act *domain.Activation
		for i := range acts {
			if acts[i].ExternalID == r.ExternalID {
				act = &acts[i]
			}
		}
		if act.State != domain.ActivationRequested {
			return s.lateResult(ctx, order, *act, r)
		}
		if r.State == domain.ActivationCompleted {
			return s.activationCompleted(ctx, order, acts, act)
		}
		act.State, act.Reason, act.UpdatedAt = domain.ActivationFailed, r.Reason, s.now()
		if err := s.repo.SaveActivation(ctx, *act); err != nil {
			return err
		}
		slog.WarnContext(ctx, "service activation failed", "serviceOrderId", order.ID, "externalId", act.ExternalID, "reason", r.Reason)
		return s.move(ctx, order, domain.StateFailed, r.FailureReason())
	})
}

func (s *Service) activationCompleted(ctx context.Context, order domain.Order, acts []domain.Activation, act *domain.Activation) error {
	act.State, act.UpdatedAt = domain.ActivationCompleted, s.now()
	if err := s.repo.SaveActivation(ctx, *act); err != nil {
		return err
	}
	slog.InfoContext(ctx, "service activated and tested", "serviceOrderId", order.ID, "externalId", act.ExternalID, "itemId", act.ItemID)
	for _, a := range acts {
		if a.State != domain.ActivationCompleted {
			return nil
		}
	}
	if order.IsTermination() {
		// The services are down: what they held goes back to the pools, then the order is complete.
		if order.State != domain.StateInProgress {
			return nil
		}
		return s.completeTermination(ctx, &order)
	}
	if order.InstallationRequired() {
		recorded, err := s.repo.InstallationRecorded(ctx, order.ProductOrderID())
		if err != nil {
			return err
		}
		if !recorded {
			return s.awaitInstallation(ctx, order)
		}
	}
	return s.move(ctx, order, domain.StateCompleted, "")
}

// lateResult handles a result that finds its activation already settled: a redelivery (same
// outcome, nothing to say), or an answer after the order gave up on it. A completed activation
// answer after that leaves its configuration on the network, so it is taken down: a compensating
// deactivation is queued in this transaction (the order stays as it is). A deactivation result has
// no configuration to take back.
func (s *Service) lateResult(ctx context.Context, order domain.Order, act domain.Activation, r domain.ActivationResult) error {
	switch {
	case act.State == r.State:
		// A redelivery.
	case act.State == domain.ActivationCancelled && r.State == domain.ActivationCompleted && !r.Deactivation:
		c := domain.NewCompensation(act, s.now())
		inserted, err := s.repo.CreateCompensation(ctx, c)
		if err != nil {
			return err
		}
		if !inserted {
			// Queued by an earlier delivery of this result: the retry asks again should it get no answer.
			return nil
		}
		slog.WarnContext(ctx, "service activation completed after its service order gave up on it, its configuration is taken down",
			"serviceOrderId", order.ID, "externalId", act.ExternalID, "serviceOrderState", order.State, "deactivationExternalId", c.ExternalID)
		return s.pub.PublishDeactivationCreate(ctx, domain.PlanCompensation(act, s.now()))
	default:
		slog.InfoContext(ctx, "service activation result after the activation was settled, ignored",
			"serviceOrderId", order.ID, "externalId", act.ExternalID, "activation", act.State, "result", r.State)
	}
	return nil
}

// compensationResult applies a result no activation of this service answers: that of a compensating
// deactivation this service queued (found by its externalId in the compensation records; a foreign id
// that merely ends :undo is not one) or of something this service did not ask for, which is ignored.
// A completed one records that the configuration is down. A failed one leaves the configuration on
// the network: it is recorded and raised (raiseCompensation). The row is locked, so a redelivery, the
// retry and a second replica take turns; a result for a compensation that is settled already
// changes nothing, except that a completed one answers an abandoned compensation after all.
func (s *Service) compensationResult(ctx context.Context, r domain.ActivationResult) error {
	c, err := s.repo.FindCompensation(ctx, r.ExternalID, true)
	if errors.Is(err, domain.ErrNotFound) {
		slog.DebugContext(ctx, "activation result for an activation this service did not request", "externalId", r.ExternalID)
		return nil
	}
	if err != nil {
		return err
	}
	answersAbandoned := c.State == domain.CompensationAbandoned && r.State == domain.ActivationCompleted
	if c.State != domain.CompensationRequested && !answersAbandoned {
		slog.InfoContext(ctx, "result of a settled compensating deactivation, ignored", "externalId", c.ExternalID, "compensation", c.State, "result", r.State)
		return nil
	}
	c.UpdatedAt = s.now()
	if r.State == domain.ActivationCompleted {
		c.State = domain.CompensationCompleted
		if err := s.repo.SaveCompensation(ctx, c); err != nil {
			return err
		}
		slog.InfoContext(ctx, "the configuration of a late activation was taken down", "externalId", c.ExternalID, "serviceOrderId", c.ServiceOrderID)
		return nil
	}
	c.State, c.Reason = domain.CompensationFailed, r.Reason
	if err := s.repo.SaveCompensation(ctx, c); err != nil {
		return err
	}
	return s.raiseCompensation(ctx, c, "the compensating deactivation failed, the configuration stays on the network")
}

// raiseCompensation makes a compensation that failed or was abandoned visible where Assurance looks:
// an Error log and evt.service.order.jeopardy.alert.created (a TMF641 ServiceOrderJeopardyAlert),
// queued in the transaction that recorded the outcome so the alert is never lost nor sent twice.
func (s *Service) raiseCompensation(ctx context.Context, c domain.Compensation, msg string) error {
	slog.ErrorContext(ctx, msg, "externalId", c.ExternalID, "serviceOrderId", c.ServiceOrderID, "itemId", c.ItemID,
		"state", c.State, "attempts", c.Attempts, "reason", c.Reason)
	return s.pub.PublishCompensationAlert(ctx, c)
}
