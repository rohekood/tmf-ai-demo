// Package usecase implements service activation: configure the service on the network, test it,
// and record and announce the result.
package usecase

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"

	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
)

// Service is the activation use case.
type Service struct {
	repo   ports.Repository
	tm     ports.TransactionManager
	pub    ports.EventPublisher
	net    ports.Network
	tester ports.ServiceTester
	now    func() time.Time
	newID  func() string
}

var _ ports.Activation = (*Service)(nil)

// New returns the use case over its ports.
func New(repo ports.Repository, tm ports.TransactionManager, pub ports.EventPublisher, net ports.Network, tester ports.ServiceTester) *Service {
	return &Service{
		repo: repo, tm: tm, pub: pub, net: net, tester: tester,
		now:   func() time.Time { return time.Now().UTC() },
		newID: uuid.NewString,
	}
}

// Activate handles the activation command of one RFS item:
//
//  1. It stores the activation as requested, once per external id; a redelivery after the result
//     was recorded returns it unchanged and announces nothing again.
//  2. It asks the network to apply the configuration, outside any transaction (the call may be
//     slow). A refusal is a result (failed); an error means the network could not be asked and is
//     returned so the command is retried (the activation stays requested).
//  3. It runs the post-activation service test. A failed test takes the configuration back
//     (best effort) and is a failed result; an error to run it is returned and retried.
//  4. It records the result and queues the result event in one transaction, under the activation's
//     row lock: a second replica that did the same work finds the result recorded and announces
//     nothing.
//
// The result is published; Service Ordering gates the completion of its service order on it
// (gap-025-service-ordering-activation).
func (s *Service) Activate(ctx context.Context, r domain.ActivationRequest) (domain.Activation, error) {
	if err := r.Validate(); err != nil {
		return domain.Activation{}, err
	}
	var a domain.Activation
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		a, _, err = s.repo.CreateActivation(ctx, domain.New(s.newID(), r, s.now()))
		return err
	})
	if err != nil {
		return domain.Activation{}, err
	}
	if a.Final() {
		slog.InfoContext(ctx, "activation already has its result", "activationId", a.ID, "externalId", a.ExternalID, "state", a.State)
		return a, nil
	}

	outcome, err := s.execute(ctx, a)
	if err != nil {
		return domain.Activation{}, err
	}
	return s.record(ctx, a.ID, outcome)
}

// execute runs the network configuration and the test and returns what to record on the activation.
func (s *Service) execute(ctx context.Context, a domain.Activation) (func(*domain.Activation, time.Time), error) {
	req := a.Request()
	ref, err := s.net.Apply(ctx, req)
	if errors.Is(err, domain.ErrRejected) {
		detail := strings.TrimPrefix(err.Error(), domain.ErrRejected.Error()+": ")
		return func(a *domain.Activation, now time.Time) { a.FailRejected(detail, now) }, nil
	}
	if err != nil {
		return nil, err
	}
	res, err := s.tester.Test(ctx, req, ref)
	if err != nil {
		return nil, err
	}
	if res.Passed {
		return func(a *domain.Activation, now time.Time) { a.Complete(ref, res.Detail, now) }, nil
	}
	rolledBack := true
	if err := s.net.Rollback(ctx, ref); err != nil {
		rolledBack = false
		slog.ErrorContext(ctx, "failed to roll back the configuration of a failed activation; it stays on the network",
			"activationId", a.ID, "externalId", a.ExternalID, "configurationRef", ref, "error", err)
	}
	return func(a *domain.Activation, now time.Time) { a.FailTest(ref, res.Detail, rolledBack, now) }, nil
}

// record stores the result under the activation's row lock and queues the result event, unless
// the activation has its result already.
func (s *Service) record(ctx context.Context, id string, apply func(*domain.Activation, time.Time)) (domain.Activation, error) {
	var a domain.Activation
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		if a, err = s.repo.LockActivation(ctx, id); err != nil {
			return err
		}
		if a.Final() {
			return nil
		}
		apply(&a, s.now())
		if err := s.repo.SaveResult(ctx, a); err != nil {
			return err
		}
		return s.pub.PublishResult(ctx, a)
	})
	if err != nil {
		return domain.Activation{}, err
	}
	slog.InfoContext(ctx, "activation finished", "activationId", a.ID, "externalId", a.ExternalID, "serviceOrderId", a.ServiceOrderID,
		"itemId", a.ItemID, "state", a.State, "reason", a.Reason)
	return a, nil
}

// GetActivation returns the activation with the id.
func (s *Service) GetActivation(ctx context.Context, id string) (domain.Activation, error) {
	return s.repo.GetActivation(ctx, id)
}

// ListActivations returns one page of activations and the total matching the filter.
func (s *Service) ListActivations(ctx context.Context, f domain.Filter, offset, limit int) ([]domain.Activation, int, error) {
	return s.repo.ListActivations(ctx, f, offset, limit)
}

// Deactivate handles the command to take one RFS item down, the end of a terminated product:
//
//  1. It stores the deactivation as requested, once per external id; a redelivery after the result
//     was recorded returns it unchanged and announces nothing again.
//  2. It finds the activation whose configuration is to go. One that does not exist, or whose
//     configuration was not applied and kept (it did not complete), leaves nothing to take back:
//     that is a failed result, so the service order is not completed on a service that may still run.
//  3. It asks the network to take the configuration back, outside any transaction. A refusal is a
//     failed result; any other error means the network could not be asked and is returned so the
//     command is retried (the deactivation stays requested). Taking back a configuration is
//     idempotent on the network side.
//  4. It records the result and queues the result event in one transaction, under the
//     deactivation's row lock.
func (s *Service) Deactivate(ctx context.Context, r domain.DeactivationRequest) (domain.Deactivation, error) {
	if err := r.Validate(); err != nil {
		return domain.Deactivation{}, err
	}
	var d domain.Deactivation
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		d, _, err = s.repo.CreateDeactivation(ctx, domain.NewDeactivation(s.newID(), r, s.now()))
		return err
	})
	if err != nil {
		return domain.Deactivation{}, err
	}
	if d.Final() {
		slog.InfoContext(ctx, "deactivation already has its result", "deactivationId", d.ID, "externalId", d.ExternalID, "state", d.State)
		return d, nil
	}

	apply, err := s.takeDown(ctx, d)
	if err != nil {
		return domain.Deactivation{}, err
	}
	return s.recordDeactivation(ctx, d.ID, apply)
}

// takeDown runs the take-back and returns what to record on the deactivation.
func (s *Service) takeDown(ctx context.Context, d domain.Deactivation) (func(*domain.Deactivation, time.Time), error) {
	act, err := s.repo.FindActivationByExternalID(ctx, d.ActivationExternalID)
	if errors.Is(err, domain.ErrNotFound) {
		return failDeactivation("no activation " + d.ActivationExternalID + " to take down"), nil
	}
	if err != nil {
		return nil, err
	}
	if act.State != domain.StateCompleted || act.ConfigurationRef == "" {
		return failDeactivation("activation " + d.ActivationExternalID + " is " + act.State + ": no configuration to take down"), nil
	}
	err = s.net.Rollback(ctx, act.ConfigurationRef)
	if errors.Is(err, domain.ErrRejected) {
		detail := strings.TrimPrefix(err.Error(), domain.ErrRejected.Error()+": ")
		return failDeactivation("deactivation rejected by the network: " + detail), nil
	}
	if err != nil {
		return nil, err
	}
	return func(d *domain.Deactivation, now time.Time) { d.Complete(act.ConfigurationRef, now) }, nil
}

func failDeactivation(reason string) func(*domain.Deactivation, time.Time) {
	return func(d *domain.Deactivation, now time.Time) { d.Fail(reason, now) }
}

// recordDeactivation stores the result under the deactivation's row lock and queues the result
// event, unless the deactivation has its result already.
func (s *Service) recordDeactivation(ctx context.Context, id string, apply func(*domain.Deactivation, time.Time)) (domain.Deactivation, error) {
	var d domain.Deactivation
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		if d, err = s.repo.LockDeactivation(ctx, id); err != nil {
			return err
		}
		if d.Final() {
			return nil
		}
		apply(&d, s.now())
		if err := s.repo.SaveDeactivation(ctx, d); err != nil {
			return err
		}
		return s.pub.PublishDeactivationResult(ctx, d)
	})
	if err != nil {
		return domain.Deactivation{}, err
	}
	slog.InfoContext(ctx, "deactivation finished", "deactivationId", d.ID, "externalId", d.ExternalID, "serviceOrderId", d.ServiceOrderID,
		"itemId", d.ItemID, "state", d.State, "reason", d.Reason)
	return d, nil
}
