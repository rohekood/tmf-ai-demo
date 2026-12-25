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
// The result is published; nothing gates service order completion on it yet (that wiring in Service
// Ordering is gap-025-service-ordering-activation).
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
