package usecase_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
)

const visitLimit = 30 * 24 * time.Hour

// installOrder is a new fibre order whose CFS item says it needs an installation visit, in
// progress with its resources requested.
func installOrder(t *testing.T, s timing, external string) domain.Order {
	t.Helper()
	r := broadband(1, false)
	r.ExternalID, r.OrderID = external, external
	r.Items[0].Characteristics = []domain.Characteristic{{Name: domain.InstallationRequiredCharacteristic, Value: "true"}}
	o, _, err := s.CreateOrder(context.Background(), r)
	require.NoError(t, err)
	require.True(t, o.InstallationRequired())
	return o
}

// activate allocates every resource order and passes every activation of the order.
func activate(t *testing.T, s timing, orderID string) {
	t.Helper()
	for _, r := range append([]domain.ResourceRequest(nil), s.repo.requests...) {
		require.NoError(t, s.ApplyResourceAnswer(context.Background(), answer(r.ExternalID, domain.RequestCompleted, "")))
	}
	for _, a := range append([]domain.Activation(nil), s.repo.activations...) {
		require.NoError(t, s.ApplyActivationResult(context.Background(), result(a.ExternalID, domain.ActivationCompleted, "")))
	}
	s.pub.events, s.pub.commands = nil, nil
}

func visit(orderID string) domain.InstallationCommand {
	return domain.InstallationCommand{OrderID: orderID, WorkOrderID: "wo-1", CompletedAt: t0}
}

func capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestInstallation_AnOrderThatNeedsTheVisitWaitsForItAfterItsActivationsPassed(t *testing.T) {
	s := newTiming()
	o := installOrder(t, s, "ord-1")

	activate(t, s, o.ID)

	got := s.repo.orders[o.ID]
	assert.Equal(t, domain.StateInProgress, got.State, "activated, but not handed over before the visit")
	require.NotNil(t, got.AwaitingInstallationSince)
	assert.Equal(t, t0, *got.AwaitingInstallationSince)
	assert.Empty(t, s.pub.events)

	require.NoError(t, s.RecordInstallation(context.Background(), visit("ord-1")))

	got = s.repo.orders[o.ID]
	assert.Equal(t, domain.StateCompleted, got.State)
	require.Len(t, s.pub.events, 1)
	assert.Equal(t, domain.StateInProgress, s.pub.events[0].previous)
	assert.Equal(t, domain.StateCompleted, s.pub.events[0].order.State)

	// A redelivery, and a second work order, complete nothing again.
	require.NoError(t, s.RecordInstallation(context.Background(), visit("ord-1")))
	second := visit("ord-1")
	second.WorkOrderID = "wo-2"
	require.NoError(t, s.RecordInstallation(context.Background(), second))
	assert.Len(t, s.pub.events, 1)
	assert.Equal(t, "wo-1", s.repo.installations["ord-1"].WorkOrderID, "the first visit stands")
}

func TestInstallation_AVisitBeforeTheLastActivationResultLetsTheResultCompleteTheOrder(t *testing.T) {
	s := newTiming()
	o := installOrder(t, s, "ord-1")
	require.NoError(t, s.RecordInstallation(context.Background(), visit("ord-1")))
	assert.Equal(t, domain.StateInProgress, s.repo.orders[o.ID].State, "still activating: the visit alone moves nothing")
	s.pub.events = nil

	activate(t, s, o.ID)

	got := s.repo.orders[o.ID]
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.Nil(t, got.AwaitingInstallationSince, "it never had to wait")
}

func TestInstallation_AVisitBeforeTheServiceOrderExistsIsRememberedForIt(t *testing.T) {
	s := newTiming()
	buf := capture(t)
	require.NoError(t, s.RecordInstallation(context.Background(), visit("ord-1")))
	assert.Contains(t, buf.String(), "serviceOrders=0")

	o := installOrder(t, s, "ord-1")
	activate(t, s, o.ID)

	assert.Equal(t, domain.StateCompleted, s.repo.orders[o.ID].State)
}

func TestInstallation_AnOrderWithoutTheCharacteristicCompletesOnItsActivationsAlone(t *testing.T) {
	s := newTiming()
	o := s.order(t, "ord-1", 1, 0)
	activate(t, s, o.ID)
	assert.Equal(t, domain.StateCompleted, s.repo.orders[o.ID].State)

	// And its visit, recorded later, changes nothing.
	require.NoError(t, s.RecordInstallation(context.Background(), visit("ord-1")))
	assert.Empty(t, s.pub.events)
}

func TestInstallation_TheVisitOfACancelledOrderIsOnlyLogged(t *testing.T) {
	s := newTiming()
	o := installOrder(t, s, "ord-1")
	activate(t, s, o.ID)
	require.NoError(t, s.CancelForProductOrder(context.Background(), "ord-1"))
	s.pub.events, s.pub.commands = nil, nil
	buf := capture(t)

	require.NoError(t, s.RecordInstallation(context.Background(), visit("ord-1")))

	assert.Equal(t, domain.StateCancelled, s.repo.orders[o.ID].State)
	assert.Empty(t, s.pub.events)
	assert.Empty(t, s.pub.commands)
	assert.Contains(t, buf.String(), "installation visit of a cancelled service order, only logged")
}

func TestInstallation_ACancelOrAFailureOfAnOrderWaitingForTheVisitTakesItsConfigurationDown(t *testing.T) {
	for name, end := range map[string]func(s timing) error{
		"cancel": func(s timing) error { return s.CancelForProductOrder(context.Background(), "ord-1") },
		"rest failure": func(s timing) error {
			_, err := s.Transition(context.Background(), domain.TransitionRequest{Order: domain.OrderRef{ExternalID: "ord-1"}, To: domain.StateFailed, Reason: "operator"})
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			s := newTiming()
			o := installOrder(t, s, "ord-1")
			activate(t, s, o.ID)

			require.NoError(t, end(s))

			deact := commandsOf(s.pub, domain.CmdServiceDeactivationCreate)
			require.Len(t, deact, 1, "one completed activation: one compensating deactivation")
			assert.Equal(t, domain.CompensationExternalID(s.repo.activations[0].ExternalID), deact[0].activation.ExternalID)
			require.Len(t, s.repo.compensations, 1)
			assert.Equal(t, domain.CompensationRequested, s.repo.compensations[0].State)
			assert.Len(t, cancels(s.pub), 1, "and the resources are given back")
		})
	}
}

func TestInstallation_AnOrderThatFailsWhileActivatingTakesNothingDown(t *testing.T) {
	s := newTiming()
	o := installOrder(t, s, "ord-1")
	for _, r := range append([]domain.ResourceRequest(nil), s.repo.requests...) {
		require.NoError(t, s.ApplyResourceAnswer(context.Background(), answer(r.ExternalID, domain.RequestCompleted, "")))
	}
	s.pub.commands = nil

	_, err := s.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: domain.StateFailed, Reason: "operator"})

	require.NoError(t, err)
	assert.Empty(t, commandsOf(s.pub, domain.CmdServiceDeactivationCreate), "only an order that waited for the visit is taken down")
}

func TestExpireAwaitingInstallation_FailsAnOrderThatWaitedTooLongAndTakesItDown(t *testing.T) {
	s := newTiming()
	o := installOrder(t, s, "ord-1")
	activate(t, s, o.ID)
	*s.at = t0.Add(visitLimit - time.Minute)
	n, err := s.ExpireAwaitingInstallation(context.Background(), visitLimit)
	require.NoError(t, err)
	assert.Zero(t, n, "not yet")
	assert.Equal(t, domain.StateInProgress, s.repo.orders[o.ID].State)

	*s.at = t0.Add(visitLimit + time.Minute)
	n, err = s.ExpireAwaitingInstallation(context.Background(), visitLimit)

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	got := s.repo.orders[o.ID]
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "fulfilment timed out: no installation visit was completed within 720h0m0s", got.Reason)
	require.Len(t, s.pub.events, 1)
	assert.Len(t, commandsOf(s.pub, domain.CmdServiceDeactivationCreate), 1)

	n, err = s.ExpireAwaitingInstallation(context.Background(), visitLimit)
	require.NoError(t, err)
	assert.Zero(t, n, "a failed order is not failed again")
}

func TestExpireAwaitingInstallation_TheFulfilmentTimeoutDoesNotFailAnOrderWaitingForTheVisit(t *testing.T) {
	s := newTiming()
	o := installOrder(t, s, "ord-1")
	activate(t, s, o.ID)
	*s.at = t0.Add(5 * limit)

	n, err := s.ExpireStale(context.Background(), limit)

	require.NoError(t, err)
	assert.Zero(t, n, "it waits on a person, not a system")
	assert.Equal(t, domain.StateInProgress, s.repo.orders[o.ID].State)
}

func TestExpireAwaitingInstallation_AnOrderHeldByAnotherTransactionOrMovedOnIsSkipped(t *testing.T) {
	s := newTiming()
	o := installOrder(t, s, "ord-1")
	activate(t, s, o.ID)
	*s.at = t0.Add(visitLimit + time.Minute)
	s.repo.held = map[string]bool{o.ID: true}

	n, err := s.ExpireAwaitingInstallation(context.Background(), visitLimit)
	require.NoError(t, err)
	assert.Zero(t, n, "the row is held: the next tick looks again")

	// A candidate list gone stale: the order completed meanwhile.
	s.repo.held = nil
	require.NoError(t, s.RecordInstallation(context.Background(), visit("ord-1")))
	s.repo.instStaleIDs = []string{o.ID}
	n, err = s.ExpireAwaitingInstallation(context.Background(), visitLimit)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, domain.StateCompleted, s.repo.orders[o.ID].State)
}

func TestInstallation_FailuresAreReturnedSoTheEventIsRedelivered(t *testing.T) {
	ctx := context.Background()
	t.Run("invalid command", func(t *testing.T) {
		err := newTiming().RecordInstallation(ctx, domain.InstallationCommand{})
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	})
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"record":   func(r *fakeRepo, _ *fakePub) { r.instRecordErr = errBoom },
		"lock":     func(r *fakeRepo, _ *fakePub) { r.instLockErr = errBoom },
		"announce": func(_ *fakeRepo, p *fakePub) { p.err = errBoom },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTiming()
			o := installOrder(t, s, "ord-1")
			activate(t, s, o.ID)
			arrange(s.repo, s.pub)
			assert.ErrorIs(t, s.RecordInstallation(ctx, visit("ord-1")), errBoom)
		})
	}
	t.Run("the installation lookup of the last activation result", func(t *testing.T) {
		s := newTiming()
		installOrder(t, s, "ord-1")
		s.repo.instFoundErr = errBoom
		for _, r := range append([]domain.ResourceRequest(nil), s.repo.requests...) {
			require.NoError(t, s.ApplyResourceAnswer(ctx, answer(r.ExternalID, domain.RequestCompleted, "")))
		}
		err := s.ApplyActivationResult(ctx, result(s.repo.activations[0].ExternalID, domain.ActivationCompleted, ""))
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("marking the wait", func(t *testing.T) {
		s := newTiming()
		installOrder(t, s, "ord-1")
		s.repo.instMarkErr = errBoom
		for _, r := range append([]domain.ResourceRequest(nil), s.repo.requests...) {
			require.NoError(t, s.ApplyResourceAnswer(ctx, answer(r.ExternalID, domain.RequestCompleted, "")))
		}
		err := s.ApplyActivationResult(ctx, result(s.repo.activations[0].ExternalID, domain.ActivationCompleted, ""))
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("taking the configuration down", func(t *testing.T) {
		for name, arrange := range map[string]func(*fakeRepo, *fakePub){
			"list":    func(r *fakeRepo, _ *fakePub) { r.actListFailAfter = r.actLists + 1 },
			"record":  func(r *fakeRepo, _ *fakePub) { r.compCreateErr = errBoom },
			"command": func(_ *fakeRepo, p *fakePub) { p.deactErr = errBoom },
		} {
			t.Run(name, func(t *testing.T) {
				s := newTiming()
				o := installOrder(t, s, "ord-1")
				activate(t, s, o.ID)
				arrange(s.repo, s.pub)
				assert.ErrorIs(t, s.CancelForProductOrder(ctx, "ord-1"), errBoom)
			})
		}
	})
	t.Run("a compensation recorded by an earlier delivery is not sent twice", func(t *testing.T) {
		s := newTiming()
		o := installOrder(t, s, "ord-1")
		activate(t, s, o.ID)
		s.repo.compensations = []domain.Compensation{domain.NewCompensation(s.repo.activations[0], t0)}
		require.NoError(t, s.CancelForProductOrder(ctx, "ord-1"))
		assert.Empty(t, commandsOf(s.pub, domain.CmdServiceDeactivationCreate))
	})
}

func TestExpireAwaitingInstallation_FailuresAreReturnedAndTheRestIsTried(t *testing.T) {
	ctx := context.Background()
	s := newTiming()
	a := installOrder(t, s, "ord-a")
	activate(t, s, a.ID)
	s.repo.instListErr = errBoom
	_, err := s.ExpireAwaitingInstallation(ctx, visitLimit)
	assert.ErrorIs(t, err, errBoom)

	s.repo.instListErr, s.repo.instAwaitLockErr = nil, errBoom
	*s.at = t0.Add(visitLimit + time.Minute)
	n, err := s.ExpireAwaitingInstallation(ctx, visitLimit)
	assert.ErrorIs(t, err, errBoom)
	assert.Zero(t, n)

	// The move of the order cannot be announced: the error is returned, the order stays as it was.
	s.repo.instAwaitLockErr = nil
	s.pub.err = errBoom
	n, err = s.ExpireAwaitingInstallation(ctx, visitLimit)
	assert.ErrorIs(t, err, errBoom)
	assert.Zero(t, n)
}

func TestExpireAwaitingInstallation_AFailingOrderDoesNotStopTheNext(t *testing.T) {
	ctx := context.Background()
	s := newTiming()
	a, b := installOrder(t, s, "ord-a"), installOrder(t, s, "ord-b")
	for _, id := range []string{a.ID, b.ID} {
		for _, r := range s.repo.requests {
			if r.ServiceOrderID == id {
				require.NoError(t, s.ApplyResourceAnswer(ctx, answer(r.ExternalID, domain.RequestCompleted, "")))
			}
		}
	}
	for _, act := range append([]domain.Activation(nil), s.repo.activations...) {
		require.NoError(t, s.ApplyActivationResult(ctx, result(act.ExternalID, domain.ActivationCompleted, "")))
	}
	*s.at = t0.Add(visitLimit + time.Minute)
	s.repo.instAwaitLockErr, s.repo.instAwaitLockErrID = errBoom, min(a.ID, b.ID) // the first candidate in id order

	n, err := s.ExpireAwaitingInstallation(ctx, visitLimit)

	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, 1, n, "the other order was still timed out")
}
