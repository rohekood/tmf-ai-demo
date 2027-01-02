// Package ports declares what the use case needs from the outside and what it offers the adapters.
package ports

import (
	"context"
	"time"

	"tmf/services/service-activation/internal/core/domain"
)

// Repository stores the activations. Every write takes the context's transaction
// (TransactionManager.Run), so the audit trigger records who changed what.
type Repository interface {
	// CreateActivation stores a requested activation unless its external id has one, and returns
	// the stored activation (the existing one when nothing was inserted) with whether it was inserted.
	CreateActivation(ctx context.Context, a domain.Activation) (stored domain.Activation, inserted bool, err error)
	// LockActivation returns the activation, locked until the transaction ends so that concurrent
	// finishers take turns, or domain.ErrNotFound.
	LockActivation(ctx context.Context, id string) (domain.Activation, error)
	// SaveResult stores the outcome fields of a.
	SaveResult(ctx context.Context, a domain.Activation) error
	// GetActivation returns the activation with the id, or domain.ErrNotFound.
	GetActivation(ctx context.Context, id string) (domain.Activation, error)
	// ListActivations returns activations newest first matching the filter; total ignores paging.
	ListActivations(ctx context.Context, f domain.Filter, offset, limit int) (activations []domain.Activation, total int, err error)
	// FindActivationByExternalID returns the activation with the external id, or domain.ErrNotFound.
	FindActivationByExternalID(ctx context.Context, externalID string) (domain.Activation, error)
	// CreateDeactivation stores a requested deactivation unless its external id has one, and returns
	// the stored deactivation (the existing one when nothing was inserted) with whether it was inserted.
	CreateDeactivation(ctx context.Context, d domain.Deactivation) (stored domain.Deactivation, inserted bool, err error)
	// LockDeactivation returns the deactivation, locked until the transaction ends, or domain.ErrNotFound.
	LockDeactivation(ctx context.Context, id string) (domain.Deactivation, error)
	// SaveDeactivation stores the outcome fields of d.
	SaveDeactivation(ctx context.Context, d domain.Deactivation) error
	// ClaimStaleActivations returns up to limit activations still requested whose last update is
	// before the time, oldest first: commands the consumer gave up on while the network was
	// unavailable. It locks them (skipping rows another transaction holds) and sets their last
	// update to now, so a second replica does not return them: call it in a short transaction of its
	// own and work on the result after it committed.
	ClaimStaleActivations(ctx context.Context, before, now time.Time, limit int) ([]domain.Activation, error)
	// ClaimStaleDeactivations is ClaimStaleActivations for deactivations.
	ClaimStaleDeactivations(ctx context.Context, before, now time.Time, limit int) ([]domain.Deactivation, error)
	// DeferActivation sets the last update of an activation that is still requested to at, so that
	// ClaimStaleActivations does not return it again before the staleness period has passed again:
	// the back-off of a resume attempt that failed. A finished activation is left alone.
	DeferActivation(ctx context.Context, id string, at time.Time) error
	// DeferDeactivation is DeferActivation for deactivations.
	DeferDeactivation(ctx context.Context, id string, at time.Time) error
}

// TransactionManager runs fn in one database transaction.
type TransactionManager interface {
	Run(ctx context.Context, fn func(ctx context.Context) error) error
}

// EventPublisher records the result events. It must be called inside TransactionManager.Run: the
// event commits or rolls back with the result.
type EventPublisher interface {
	// PublishResult records evt.service.activation.completed or .failed for the final activation.
	PublishResult(ctx context.Context, a domain.Activation) error
	// PublishDeactivationResult records evt.service.deactivation.completed or .failed for the final deactivation.
	PublishDeactivationResult(ctx context.Context, d domain.Deactivation) error
}

// Network is the secondary port to the network management system (NMS) that configures the
// service. Both calls are idempotent on the activation's external id: the command is retried after
// a transient failure, and a second replica may apply it again. An adapter must pass the contract
// test of internal/adapter/nms (TestNetworkContract, docs/interfaces/external/nms.md s.10).
//
// Rollback against a second Apply: the apply runs outside the transaction, so a replica may take a
// configuration back (after a failed test) while another replica, handling a redelivery of the same
// command, is still applying it, and re-create it under the same reference. The use case
// reconciles this (Service.record): a replica that finds another's result recorded and that
// applied a configuration the result does not keep calls Rollback again. That only works because
// Rollback of a reference that is gone or never existed succeeds; an adapter that fails on it
// breaks the reconciliation.
type Network interface {
	// Apply configures the service and returns the network's reference to the configuration. It
	// returns an error wrapping domain.ErrRejected when the network refuses; any other error means
	// the network could not be asked and the command is retried.
	Apply(ctx context.Context, r domain.ActivationRequest) (ref string, err error)
	// Rollback takes a configuration back: after a failed test, and when the service is
	// deactivated (its product was terminated). For a deactivation an error wrapping
	// domain.ErrRejected is a definite refusal, recorded as a failed deactivation; any other
	// error means the network could not be asked and the command is retried.
	Rollback(ctx context.Context, ref string) error
}

// TestResult is the outcome of a post-activation service test.
type TestResult struct {
	Passed bool
	Detail string
}

// ServiceTester runs the post-activation service test of a configured service.
type ServiceTester interface {
	// Test checks the service configured as ref. A test that ran and failed is a result with
	// Passed false; an error means the test could not run and the command is retried.
	Test(ctx context.Context, r domain.ActivationRequest, ref string) (TestResult, error)
}

// Activation is what the command handler and the REST handlers call.
type Activation interface {
	// Activate handles the command: it configures the service, tests it and records and announces
	// the result, once per external id (a redelivery returns the stored activation).
	Activate(ctx context.Context, r domain.ActivationRequest) (domain.Activation, error)
	GetActivation(ctx context.Context, id string) (domain.Activation, error)
	ListActivations(ctx context.Context, f domain.Filter, offset, limit int) ([]domain.Activation, int, error)
	// Deactivate handles the command to take down an activated service: it takes the configuration of
	// the activation back from the network and records and announces the result, once per external
	// id (a redelivery returns the stored deactivation and announces its result again).
	Deactivate(ctx context.Context, r domain.DeactivationRequest) (domain.Deactivation, error)
}

// Resumer finishes the commands the consumer gave up on while the network was unavailable.
type Resumer interface {
	// Resume finishes the activations and deactivations that are still requested although they were
	// last updated before the time (the consumer retries a command a few times, then dead-letters
	// it; the network may be back by now), up to limit of each kind. It returns how many it brought
	// to a result. Each is handled exactly like its command's redelivery would be: retried until the
	// retry budget is used up, then failed.
	Resume(ctx context.Context, before time.Time, limit int) (resumed int, err error)
}
