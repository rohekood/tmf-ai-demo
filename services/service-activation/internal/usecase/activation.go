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
	// budget is how long a command is retried while the network cannot be asked; 0 retries for ever.
	budget time.Duration
}

var (
	_ ports.Activation = (*Service)(nil)
	_ ports.Resumer    = (*Service)(nil)
)

// New returns the use case over its ports.
func New(repo ports.Repository, tm ports.TransactionManager, pub ports.EventPublisher, net ports.Network, tester ports.ServiceTester) *Service {
	return &Service{
		repo: repo, tm: tm, pub: pub, net: net, tester: tester,
		now:   func() time.Time { return time.Now().UTC() },
		newID: uuid.NewString,
	}
}

// WithRetryBudget makes the use case give up on a command whose network calls have kept failing
// transiently for budget since the command was first stored: the activation or deactivation is then
// recorded as failed (and announced) instead of being retried until the dead-letter queue leaves it
// requested for good. A budget of 0 (the default) retries for ever. It returns the service.
func (s *Service) WithRetryBudget(budget time.Duration) *Service {
	s.budget = budget
	return s
}

// exhausted reports whether a command stored at created has used up its retry budget.
func (s *Service) exhausted(created time.Time) bool {
	return s.budget > 0 && s.now().Sub(created) >= s.budget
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

	return s.finishActivation(ctx, a)
}

// finishActivation runs the network work of a requested activation and records the result.
func (s *Service) finishActivation(ctx context.Context, a domain.Activation) (domain.Activation, error) {
	outcome, err := s.execute(ctx, a)
	if err != nil {
		return domain.Activation{}, err
	}
	return s.record(ctx, a, outcome)
}

// outcome is what to record on an activation, and the configuration this replica applied for it
// (empty when it applied none).
type outcome struct {
	apply func(*domain.Activation, time.Time)
	ref   string
}

// execute runs the network configuration and the test and returns what to record on the activation.
func (s *Service) execute(ctx context.Context, a domain.Activation) (outcome, error) {
	req := a.Request()
	ref, err := s.net.Apply(ctx, req)
	if errors.Is(err, domain.ErrRejected) {
		detail := strings.TrimPrefix(err.Error(), domain.ErrRejected.Error()+": ")
		return outcome{apply: func(a *domain.Activation, now time.Time) { a.FailRejected(detail, now) }}, nil
	}
	if err != nil {
		return s.retryOrGiveUp(ctx, a, "", err)
	}
	res, err := s.tester.Test(ctx, req, ref)
	if err != nil {
		return s.retryOrGiveUp(ctx, a, ref, err)
	}
	if res.Passed {
		return outcome{ref: ref, apply: func(a *domain.Activation, now time.Time) { a.Complete(ref, res.Detail, now) }}, nil
	}
	rolledBack := s.rollback(ctx, a, ref)
	return outcome{ref: ref, apply: func(a *domain.Activation, now time.Time) { a.FailTest(ref, res.Detail, rolledBack, now) }}, nil
}

// retryOrGiveUp handles a network call that could not be answered: the command is retried (the
// error is returned) until its retry budget is used up, then the activation fails. ref is the
// configuration applied before the test could not run, empty when nothing was applied; it is taken
// back (best effort) when giving up.
func (s *Service) retryOrGiveUp(ctx context.Context, a domain.Activation, ref string, cause error) (outcome, error) {
	if !s.exhausted(a.CreatedAt) {
		return outcome{}, cause
	}
	slog.ErrorContext(ctx, "the network stayed unavailable for the whole retry budget: giving up on the activation",
		"activationId", a.ID, "externalId", a.ExternalID, "budget", s.budget, "error", cause)
	rolledBack := false
	if ref != "" {
		rolledBack = s.rollback(ctx, a, ref)
	}
	detail := cause.Error()
	return outcome{ref: ref, apply: func(a *domain.Activation, now time.Time) { a.FailUnavailable(ref, detail, rolledBack, now) }}, nil
}

// rollback takes the configuration ref of a failed activation back, best effort: a failure is
// logged and reported as false, and the configuration stays on the network.
func (s *Service) rollback(ctx context.Context, a domain.Activation, ref string) bool {
	if err := s.net.Rollback(ctx, ref); err != nil {
		slog.ErrorContext(ctx, "failed to roll back the configuration of a failed activation; it stays on the network",
			"activationId", a.ID, "externalId", a.ExternalID, "configurationRef", ref, "error", err)
		return false
	}
	return true
}

// record stores the result under the activation's row lock and queues the result event, unless
// the activation has its result already (another replica recorded it first). In that case a
// configuration this replica applied is reconciled with the recorded result: a replica that rolled
// the configuration back after a failed test, or gave up, may have been overtaken by another that
// was still applying, which re-created it; taking it back again is idempotent (ports.Network).
func (s *Service) record(ctx context.Context, activation domain.Activation, o outcome) (domain.Activation, error) {
	var a domain.Activation
	recorded := false
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		if a, err = s.repo.LockActivation(ctx, activation.ID); err != nil {
			return err
		}
		if a.Final() {
			return nil
		}
		o.apply(&a, s.now())
		if err := s.repo.SaveResult(ctx, a); err != nil {
			return err
		}
		recorded = true
		return s.pub.PublishResult(ctx, a)
	})
	if err != nil {
		return domain.Activation{}, err
	}
	if !recorded && o.ref != "" && (a.State != domain.StateCompleted || a.ConfigurationRef != o.ref) {
		slog.WarnContext(ctx, "another replica recorded a result that does not keep the configuration this one applied: taking it back",
			"activationId", a.ID, "externalId", a.ExternalID, "state", a.State, "configurationRef", o.ref)
		s.rollback(ctx, a, o.ref)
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
//     was recorded returns it unchanged and announces it again (the same event, queued anew), so a
//     caller whose copy of the result event was lost and that sends the command again recovers it.
//     The network is not asked again.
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
		slog.InfoContext(ctx, "deactivation already has its result, announcing it again", "deactivationId", d.ID, "externalId", d.ExternalID, "state", d.State)
		if err := s.tm.Run(ctx, func(ctx context.Context) error { return s.pub.PublishDeactivationResult(ctx, d) }); err != nil {
			return domain.Deactivation{}, err
		}
		return d, nil
	}

	return s.finishDeactivation(ctx, d)
}

// finishDeactivation takes the configuration of a requested deactivation back and records the result.
func (s *Service) finishDeactivation(ctx context.Context, d domain.Deactivation) (domain.Deactivation, error) {
	apply, err := s.takeDown(ctx, d)
	if err != nil {
		return domain.Deactivation{}, err
	}
	return s.recordDeactivation(ctx, d.ID, apply)
}

// Resume finishes the requested activations and deactivations last updated before the time. An
// item that fails again (the network is still unavailable, inside its retry budget) is logged and
// deferred: its last update moves to now, so it is not picked up again before the staleness period
// has passed again and a still-failing head of the queue cannot starve newer commands. The commands
// are claimed (locked with SKIP LOCKED and their last update bumped, in a short transaction) before
// the network is called, so two replicas never work on the same command. The retry
// budget is still measured from when the command was stored. Only a failure to list them is returned.
func (s *Service) Resume(ctx context.Context, before time.Time, limit int) (int, error) {
	var (
		acts   []domain.Activation
		deacts []domain.Deactivation
	)
	// The claim is a short transaction of its own: it locks the stale rows and bumps their last
	// update, so a second replica skips them; the network is called after it committed.
	err := s.tm.Run(ctx, func(ctx context.Context) error {
		var err error
		now := s.now()
		if acts, err = s.repo.ClaimStaleActivations(ctx, before, now, limit); err != nil {
			return err
		}
		deacts, err = s.repo.ClaimStaleDeactivations(ctx, before, now, limit)
		return err
	})
	if err != nil {
		return 0, err
	}
	resumed := 0
	for _, a := range acts {
		if _, err := s.finishActivation(ctx, a); err != nil {
			slog.WarnContext(ctx, "resuming the activation failed, it is tried again later", "activationId", a.ID, "externalId", a.ExternalID, "error", err)
			s.deferAttempt(ctx, func(ctx context.Context) error { return s.repo.DeferActivation(ctx, a.ID, s.now()) }, a.ID)
			continue
		}
		resumed++
	}
	for _, d := range deacts {
		if _, err := s.finishDeactivation(ctx, d); err != nil {
			slog.WarnContext(ctx, "resuming the deactivation failed, it is tried again later", "deactivationId", d.ID, "externalId", d.ExternalID, "error", err)
			s.deferAttempt(ctx, func(ctx context.Context) error { return s.repo.DeferDeactivation(ctx, d.ID, s.now()) }, d.ID)
			continue
		}
		resumed++
	}
	return resumed, nil
}

// deferAttempt records the back-off of a failed resume attempt; failing to do so is only logged,
// the command is then retried on the next run.
func (s *Service) deferAttempt(ctx context.Context, fn func(context.Context) error, id string) {
	if err := s.tm.Run(ctx, fn); err != nil {
		slog.WarnContext(ctx, "could not back off a command that failed to resume", "id", id, "error", err)
	}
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
		if !s.exhausted(d.CreatedAt) {
			return nil, err
		}
		slog.ErrorContext(ctx, "the network stayed unavailable for the whole retry budget: giving up on the deactivation",
			"deactivationId", d.ID, "externalId", d.ExternalID, "budget", s.budget, "error", err)
		return failDeactivation("network unavailable, gave up retrying: " + err.Error()), nil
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
