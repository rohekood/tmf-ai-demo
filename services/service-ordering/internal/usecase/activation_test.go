package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

// allocated is an order whose n resource orders all completed: the activations are requested.
func allocated(t *testing.T, n int) (*fakeRepoSvc, domain.Order) {
	t.Helper()
	svc, repo, pub, o := started(t, n)
	for _, r := range append([]domain.ResourceRequest(nil), repo.requests...) {
		require.NoError(t, svc.ApplyResourceAnswer(context.Background(), answer(r.ExternalID, domain.RequestCompleted, "")))
	}
	pub.events, pub.commands = nil, nil
	return &fakeRepoSvc{svc: svc, repo: repo, pub: pub}, o
}

func activationStates(repo *fakeRepo) []string {
	var out []string
	for _, a := range repo.activations {
		out = append(out, a.State)
	}
	return out
}

func TestApplyActivationResult_CompletesTheOrderOnlyWhenEveryActivationPassed(t *testing.T) {
	f, o := allocated(t, 2)
	ctx := context.Background()
	a, b := f.repo.activations[0].ExternalID, f.repo.activations[1].ExternalID

	require.NoError(t, f.svc.ApplyActivationResult(ctx, result(b, domain.ActivationCompleted, "")))
	assert.Equal(t, domain.StateInProgress, f.repo.orders[o.ID].State, "one of two passed is not the order")
	assert.Empty(t, f.pub.events)

	require.NoError(t, f.svc.ApplyActivationResult(ctx, result(a, domain.ActivationCompleted, "")))
	got := f.repo.orders[o.ID]
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.NotNil(t, got.CompletedAt)
	require.Len(t, f.pub.events, 1)
	assert.Equal(t, domain.StateCompleted, f.pub.events[0].order.State)
	assert.Equal(t, domain.StateInProgress, f.pub.events[0].previous)
	assert.Equal(t, []string{domain.ActivationCompleted, domain.ActivationCompleted}, activationStates(f.repo))
	assert.Empty(t, cancels(f.pub), "a completed order keeps its resources")

	// A redelivery changes and announces nothing.
	require.NoError(t, f.svc.ApplyActivationResult(ctx, result(a, domain.ActivationCompleted, "")))
	assert.Len(t, f.pub.events, 1)
}

func TestApplyActivationResult_AFailedResultFailsTheOrderWithTheReasonAndGivesBack(t *testing.T) {
	f, o := allocated(t, 3)
	ctx := context.Background()
	a, b := f.repo.activations[0].ExternalID, f.repo.activations[1].ExternalID
	require.NoError(t, f.svc.ApplyActivationResult(ctx, result(a, domain.ActivationCompleted, "")))

	require.NoError(t, f.svc.ApplyActivationResult(ctx, result(b, domain.ActivationFailed, "post-activation test failed: no sync")))

	got := f.repo.orders[o.ID]
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "service activation failed: post-activation test failed: no sync", got.Reason)
	require.Len(t, f.pub.events, 1)
	assert.Equal(t, domain.StateFailed, f.pub.events[0].order.State)
	assert.Equal(t, []string{domain.ActivationCompleted, domain.ActivationFailed, domain.ActivationCancelled}, activationStates(f.repo),
		"the activation still waiting is cancelled, so its result is ignored")
	assert.Equal(t, "post-activation test failed: no sync", f.repo.activations[1].Reason)
	assert.Len(t, cancels(f.pub), 3, "every allocated resource is given back")
	assert.Equal(t, got.Reason, cancels(f.pub)[0].reason)

	// The late result of the cancelled activation, either way, and a redelivery change nothing.
	c := f.repo.activations[2].ExternalID
	f.pub.events, f.pub.commands = nil, nil
	for _, r := range []domain.ActivationResult{
		result(c, domain.ActivationCompleted, ""), result(c, domain.ActivationFailed, "x"), result(b, domain.ActivationFailed, "x"),
		result(a, domain.ActivationFailed, "x"), result(b, domain.ActivationCompleted, ""),
	} {
		require.NoError(t, f.svc.ApplyActivationResult(ctx, r))
	}
	assert.Equal(t, domain.StateFailed, f.repo.orders[o.ID].State)
	assert.Equal(t, []string{domain.ActivationCompleted, domain.ActivationFailed, domain.ActivationCancelled}, activationStates(f.repo))
	assert.Empty(t, f.pub.events)
	assert.Empty(t, f.pub.commands)
}

func TestApplyActivationResult_AFailureWithoutAReasonAndALongOneStillNameTheCause(t *testing.T) {
	f, o := allocated(t, 1)
	require.NoError(t, f.svc.ApplyActivationResult(context.Background(), result(f.repo.activations[0].ExternalID, domain.ActivationFailed, "")))
	assert.Equal(t, "service activation failed", f.repo.orders[o.ID].Reason)

	f, o = allocated(t, 1)
	require.NoError(t, f.svc.ApplyActivationResult(context.Background(),
		result(f.repo.activations[0].ExternalID, domain.ActivationFailed, strings.Repeat("é", 400))))
	assert.Len(t, []rune(f.repo.orders[o.ID].Reason), 256)
}

func TestApplyActivationResult_ACancelOrAFailureOfTheOrderMakesALaterResultIgnored(t *testing.T) {
	for _, to := range []string{domain.StateCancelled, domain.StateFailed} {
		t.Run(to, func(t *testing.T) {
			f, o := allocated(t, 1)
			_, err := f.svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: to, Reason: "operator"})
			require.NoError(t, err)
			require.Equal(t, []string{domain.ActivationCancelled}, activationStates(f.repo))
			f.pub.events, f.pub.commands = nil, nil

			var buf bytes.Buffer
			old := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
			t.Cleanup(func() { slog.SetDefault(old) })
			require.NoError(t, f.svc.ApplyActivationResult(context.Background(), result(f.repo.activations[0].ExternalID, domain.ActivationCompleted, "")))

			assert.Equal(t, to, f.repo.orders[o.ID].State, "the order is not completed behind its cancel or failure")
			assert.Empty(t, f.pub.events)
			assert.Empty(t, f.pub.commands)
			assert.Equal(t, []string{domain.ActivationCancelled}, activationStates(f.repo))
			assert.Contains(t, buf.String(), "the configuration stays on the network", "an operator can find it")
		})
	}
}

func TestApplyActivationResult_AnActivationThisServiceDidNotRequestIsIgnored(t *testing.T) {
	f, o := allocated(t, 1)

	require.NoError(t, f.svc.ApplyActivationResult(context.Background(), result("someone-elses", domain.ActivationCompleted, "")))

	assert.Equal(t, domain.StateInProgress, f.repo.orders[o.ID].State)
	assert.Empty(t, f.pub.events)
}

func TestApplyActivationResult_ACompletedOrderMovedByRESTIsNotMovedAgain(t *testing.T) {
	f, o := allocated(t, 1)
	_, err := f.svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: domain.StateCompleted})
	require.NoError(t, err)
	f.pub.events = nil

	require.NoError(t, f.svc.ApplyActivationResult(context.Background(), result(f.repo.activations[0].ExternalID, domain.ActivationCompleted, "")))

	assert.Equal(t, domain.StateCompleted, f.repo.orders[o.ID].State)
	assert.Empty(t, f.pub.events)
}

func TestApplyActivationResult_Failures(t *testing.T) {
	boom := errors.New("boom")
	ctx := context.Background()
	t.Run("invalid result", func(t *testing.T) {
		f, _ := allocated(t, 1)
		assert.ErrorIs(t, f.svc.ApplyActivationResult(ctx, domain.ActivationResult{State: domain.ActivationCompleted}), domain.ErrInvalidRequest)
		assert.ErrorIs(t, f.svc.ApplyActivationResult(ctx, result(strings.Repeat("x", 129), domain.ActivationCompleted, "")), domain.ErrInvalidRequest)
	})
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"find activation":  func(r *fakeRepo, _ *fakePub) { r.actFindErr = boom },
		"find order":       func(r *fakeRepo, _ *fakePub) { r.findErr = boom },
		"list activations": func(r *fakeRepo, _ *fakePub) { r.actListErr = boom },
		"save activation":  func(r *fakeRepo, _ *fakePub) { r.actSaveErr = boom },
		"save order":       func(r *fakeRepo, _ *fakePub) { r.saveErr = boom },
		"publish the move": func(_ *fakeRepo, p *fakePub) { p.err = boom },
	} {
		for _, state := range []string{domain.ActivationCompleted, domain.ActivationFailed} {
			t.Run(name+" "+state, func(t *testing.T) {
				f, _ := allocated(t, 1)
				arrange(f.repo, f.pub)
				assert.ErrorIs(t, f.svc.ApplyActivationResult(ctx, result(f.repo.activations[0].ExternalID, state, "x")), boom)
			})
		}
	}
	t.Run("give back fails", func(t *testing.T) {
		f, _ := allocated(t, 2)
		f.pub.cmdErr = boom
		assert.ErrorIs(t, f.svc.ApplyActivationResult(ctx, result(f.repo.activations[0].ExternalID, domain.ActivationFailed, "x")), boom)
	})
	t.Run("cancelling the other activations fails", func(t *testing.T) {
		f, _ := allocated(t, 2)
		// The first save (the failed one) works, the second (the other's cancel) does not.
		f.repo.actSaveFailAfter = 1
		assert.ErrorIs(t, f.svc.ApplyActivationResult(ctx, result(f.repo.activations[0].ExternalID, domain.ActivationFailed, "x")), errBoom)
	})
}

func TestTransition_CancelActivationsFailuresRollBack(t *testing.T) {
	for name, arrange := range map[string]func(*fakeRepo){
		"list": func(r *fakeRepo) { r.actListErr = errBoom },
		"save": func(r *fakeRepo) { r.actSaveErr = errBoom },
	} {
		t.Run(name, func(t *testing.T) {
			f, o := allocated(t, 1)
			arrange(f.repo)
			_, err := f.svc.Transition(context.Background(), domain.TransitionRequest{Order: byID(o.ID), To: domain.StateCancelled})
			assert.ErrorIs(t, err, errBoom)
		})
	}
}

func TestExpireStale_AnOrderWaitingForActivationResultsTimesOutFromTheActivationRequest(t *testing.T) {
	s := newTiming()
	o := s.order(t, "ord-1", 2, 0)
	// The allocation took 40 minutes (past the limit, but it answered): the activation starts then.
	*s.at = t0.Add(40 * time.Minute)
	for _, r := range append([]domain.ResourceRequest(nil), s.repo.requests...) {
		require.NoError(t, s.ApplyResourceAnswer(context.Background(), answer(r.ExternalID, domain.RequestCompleted, "")))
	}
	require.Len(t, s.repo.activations, 2)
	require.NoError(t, s.ApplyActivationResult(context.Background(), result(s.repo.activations[0].ExternalID, domain.ActivationCompleted, "")))
	events := len(s.pub.events)

	// The order is past the limit from its start, but the activation has waited only 29 minutes.
	*s.at = t0.Add(40*time.Minute + limit - time.Minute)
	n, err := s.ExpireStale(context.Background(), limit)
	require.NoError(t, err)
	assert.Zero(t, n, "the activation has its own budget")
	assert.Equal(t, domain.StateInProgress, s.repo.orders[o.ID].State)

	*s.at = t0.Add(40*time.Minute + limit + time.Second)
	n, err = s.ExpireStale(context.Background(), limit)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	got := s.repo.orders[o.ID]
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "fulfilment timed out: service activation gave no result within 30m0s", got.Reason)
	assert.Len(t, s.pub.events, events+1)
	assert.Equal(t, []string{domain.ActivationCompleted, domain.ActivationCancelled}, activationStates(s.repo))
	assert.Len(t, cancels(s.pub), 2, "the allocated resources are given back")

	// A late result changes nothing, and the monitor does not fail it again.
	require.NoError(t, s.ApplyActivationResult(context.Background(), result(s.repo.activations[1].ExternalID, domain.ActivationCompleted, "")))
	assert.Equal(t, domain.StateFailed, s.repo.orders[o.ID].State)
	assert.Len(t, s.pub.events, events+1)
	n, err = s.ExpireStale(context.Background(), limit)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestExpireStale_ActivationListFailureIsReturned(t *testing.T) {
	s := newTiming()
	s.order(t, "ord-1", 1, 2*limit)
	s.repo.actListErr = errBoom

	n, err := s.ExpireStale(context.Background(), limit)

	assert.ErrorIs(t, err, errBoom)
	assert.Zero(t, n)
}

// fakeRepoSvc bundles a service with its fakes.
type fakeRepoSvc struct {
	svc  *usecase.Service
	repo *fakeRepo
	pub  *fakePub
}
