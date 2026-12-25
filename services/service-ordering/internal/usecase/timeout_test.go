package usecase_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

const limit = 30 * time.Minute

// timing is an allocating service whose clock the test moves.
type timing struct {
	*usecase.Service
	repo *fakeRepo
	pub  *fakePub
	at   *time.Time
}

func newTiming() timing {
	repo, pub, at := newRepo(), &fakePub{}, t0
	svc := usecase.New(repo, &fakeTM{}, pub, usecase.WithClock(func() time.Time { return at }), usecase.WithResourceAllocation(true))
	return timing{svc, repo, pub, &at}
}

// order stores a new in-progress order with rfs resource orders requested and moves the clock by age.
func (s timing) order(t *testing.T, external string, rfs int, age time.Duration) domain.Order {
	t.Helper()
	r := broadband(rfs, false)
	r.ExternalID = external
	o, _, err := s.CreateOrder(context.Background(), r)
	require.NoError(t, err)
	*s.at = t0.Add(age)
	return o
}

func TestExpireStale_FailsAnOrderPastTheLimitAndReleasesItsResources(t *testing.T) {
	s := newTiming()
	o := s.order(t, "ord-1", 2, limit+time.Second)
	// One resource order completed meanwhile: it holds resources, the other is still unanswered.
	require.NoError(t, s.ApplyResourceAnswer(context.Background(), answer(o.ID+":i1.2", domain.RequestCompleted, "")))
	events := len(s.pub.events)

	n, err := s.ExpireStale(context.Background(), limit)

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	got := s.repo.orders[o.ID]
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "fulfilment timed out: resource allocation gave no answer within 30m0s", got.Reason)
	require.Len(t, s.pub.events, events+1)
	assert.Equal(t, domain.StateInProgress, s.pub.events[events].previous)
	for _, r := range s.repo.requests {
		assert.Equal(t, domain.RequestReleased, r.State, r.ExternalID)
	}
	require.Len(t, cancels(s.pub), 2, "the completed and the unanswered one are given back")
	assert.Equal(t, got.Reason, cancels(s.pub)[0].reason)
}

func TestExpireStale_LeavesWhatIsNotStaleOrNotWaiting(t *testing.T) {
	s := newTiming()
	fresh := s.order(t, "fresh", 1, limit) // exactly at the limit is not past it
	// An operator moved this order in progress by hand: no resource order, nothing to wait for.
	manual, _, err := s.CreateOrder(context.Background(), request())
	require.NoError(t, err)
	_, err = s.Transition(context.Background(), domain.TransitionRequest{Order: domain.OrderRef{ID: manual.ID}, To: domain.StateInProgress})
	require.NoError(t, err)
	*s.at = t0.Add(10 * limit)
	// An order whose answers all came is completed.
	done := s.order(t, "done", 1, 10*limit)
	require.NoError(t, s.ApplyResourceAnswer(context.Background(), answer(done.ID+":i1.2", domain.RequestCompleted, "")))
	*s.at = t0.Add(10*limit + limit) // fresh and done are old now; only the unanswered ones may expire
	commands := len(s.pub.commands)

	n, err := s.ExpireStale(context.Background(), limit)

	require.NoError(t, err)
	assert.Equal(t, 1, n, "only the order that waits for an answer")
	assert.Equal(t, domain.StateFailed, s.repo.orders[fresh.ID].State)
	assert.Equal(t, domain.StateInProgress, s.repo.orders[manual.ID].State)
	assert.Equal(t, domain.StateCompleted, s.repo.orders[done.ID].State)
	assert.Len(t, s.pub.commands, commands+1)
}

func TestExpireStale_NothingPastTheLimit(t *testing.T) {
	s := newTiming()
	o := s.order(t, "ord-1", 1, limit)

	n, err := s.ExpireStale(context.Background(), limit)

	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, domain.StateInProgress, s.repo.orders[o.ID].State)
}

func TestExpireStale_AnOrderTheAnswerOrAnotherReplicaHoldsIsSkippedAndTriedAgainNextTick(t *testing.T) {
	s := newTiming()
	o := s.order(t, "ord-1", 1, 2*limit)
	s.repo.held = map[string]bool{o.ID: true}

	n, err := s.ExpireStale(context.Background(), limit)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, domain.StateInProgress, s.repo.orders[o.ID].State)

	delete(s.repo.held, o.ID)
	n, err = s.ExpireStale(context.Background(), limit)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	assert.Equal(t, domain.StateFailed, s.repo.orders[o.ID].State)
}

func TestExpireStale_ACandidateThatMovedOnIsLeftAlone(t *testing.T) {
	s := newTiming()
	completed := s.order(t, "completed", 1, 0)
	require.NoError(t, s.ApplyResourceAnswer(context.Background(), answer(completed.ID+":i1.2", domain.RequestCompleted, "")))
	// In progress with every request answered: nothing is waiting any more.
	answered := s.order(t, "answered", 1, 2*limit)
	for i := range s.repo.requests {
		if s.repo.requests[i].ServiceOrderID == answered.ID {
			s.repo.requests[i].State = domain.RequestCompleted
		}
	}
	s.repo.staleIDs = []string{completed.ID, answered.ID, "gone"}
	commands, events := len(s.pub.commands), len(s.pub.events)

	n, err := s.ExpireStale(context.Background(), limit)

	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Equal(t, domain.StateCompleted, s.repo.orders[completed.ID].State)
	assert.Equal(t, domain.StateInProgress, s.repo.orders[answered.ID].State)
	assert.Len(t, s.pub.commands, commands)
	assert.Len(t, s.pub.events, events)
}

func TestExpireStale_ALateAnswerAfterTheTimeoutIsReleasedAgainAndNeverRevivesTheOrder(t *testing.T) {
	s := newTiming()
	o := s.order(t, "ord-1", 1, 2*limit)
	_, err := s.ExpireStale(context.Background(), limit)
	require.NoError(t, err)
	require.Len(t, cancels(s.pub), 1)
	events := len(s.pub.events)

	// The resource order completes after all: its resources are given back again, twice for a
	// redelivery, and the order stays failed.
	for i := 0; i < 2; i++ {
		require.NoError(t, s.ApplyResourceAnswer(context.Background(), answer(o.ID+":i1.2", domain.RequestCompleted, "")))
	}
	require.NoError(t, s.ApplyResourceAnswer(context.Background(), answer(o.ID+":i1.2", domain.RequestFailed, "late")))

	assert.Len(t, cancels(s.pub), 3)
	assert.Equal(t, domain.StateFailed, s.repo.orders[o.ID].State)
	assert.Equal(t, domain.RequestReleased, s.repo.requests[0].State)
	assert.Len(t, s.pub.events, events, "no second state change")

	// And the monitor does not fail it again.
	n, err := s.ExpireStale(context.Background(), limit)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestExpireStale_Failures(t *testing.T) {
	boom := errors.New("boom")
	for name, arrange := range map[string]func(*fakeRepo, *fakePub){
		"the lookup fails":             func(r *fakeRepo, _ *fakePub) { r.staleListErr = boom },
		"the lock fails":               func(r *fakeRepo, _ *fakePub) { r.lockErr = boom },
		"the requests cannot be read":  func(r *fakeRepo, _ *fakePub) { r.reqListErr = boom },
		"the order cannot be saved":    func(r *fakeRepo, _ *fakePub) { r.saveErr = boom },
		"the event cannot be written":  func(_ *fakeRepo, p *fakePub) { p.err = boom },
		"the release cannot be queued": func(_ *fakeRepo, p *fakePub) { p.cmdErr = boom },
	} {
		t.Run(name, func(t *testing.T) {
			s := newTiming()
			s.order(t, "ord-1", 1, 2*limit)
			arrange(s.repo, s.pub)

			n, err := s.ExpireStale(context.Background(), limit)

			assert.ErrorIs(t, err, boom)
			assert.Zero(t, n)
		})
	}
}

func TestExpireStale_AFailingOrderDoesNotStopTheOthers(t *testing.T) {
	boom := errors.New("boom")
	s := newTiming()
	first := s.order(t, "ord-1", 1, 0)
	second := s.order(t, "ord-2", 1, 2*limit)
	calls := 0
	s.repo.lockHook = func(string) {
		if calls++; calls == 1 {
			s.repo.lockErr = boom
		} else {
			s.repo.lockErr = nil
		}
	}

	n, err := s.ExpireStale(context.Background(), limit)

	assert.ErrorIs(t, err, boom, "the first error is returned after the rest were tried")
	assert.Equal(t, 1, n)
	states := []string{s.repo.orders[first.ID].State, s.repo.orders[second.ID].State}
	assert.ElementsMatch(t, []string{domain.StateInProgress, domain.StateFailed}, states)
}

func TestExpireStale_AtMostABatchPerCall(t *testing.T) {
	s := newTiming()
	for i := 0; i < 101; i++ {
		s.order(t, "ord-"+string(rune('a'+i%26))+string(rune('a'+i/26)), 1, 0)
	}
	*s.at = t0.Add(2 * limit)

	n, err := s.ExpireStale(context.Background(), limit)
	require.NoError(t, err)
	assert.Equal(t, 100, n)
	n, err = s.ExpireStale(context.Background(), limit)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the rest wait for the next tick")
}
