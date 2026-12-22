package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

var t0 = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

// fakeClock is the injected clock.
type fakeClock struct{ now time.Time }

func (c *fakeClock) Now() time.Time { return c.now }

// stateRepo is a stateful in-memory repository: it lists and updates the sagas
// it holds, so repeated ticks see the effect of the earlier ones.
type stateRepo struct {
	*mockSagaRepository
	sagas  map[string]*domain.SagaInstance
	events []domain.OutboxEvent
}

func newStateRepo(sagas ...*domain.SagaInstance) *stateRepo {
	r := &stateRepo{mockSagaRepository: &mockSagaRepository{}, sagas: map[string]*domain.SagaInstance{}}
	for _, s := range sagas {
		r.sagas[s.ID] = s
	}
	r.listStale = func(_ context.Context, statuses []domain.SagaStatus, cutoff time.Time, _ int) ([]string, error) {
		var ids []string
		for id, s := range r.sagas {
			for _, st := range statuses {
				if s.Status == st && s.UpdatedAt.Before(cutoff) {
					ids = append(ids, id)
				}
			}
		}
		return ids, nil
	}
	r.get = func(_ context.Context, id string) (*domain.SagaInstance, error) {
		s, ok := r.sagas[id]
		if !ok {
			return nil, nil
		}
		cp := *s
		return &cp, nil
	}
	r.update = func(_ context.Context, s *domain.SagaInstance, ev []domain.OutboxEvent) error {
		cp := *s
		r.sagas[s.ID] = &cp
		r.events = append(r.events, ev...)
		return nil
	}
	return r
}

func saga(id string, status domain.SagaStatus, step domain.SagaStep, updated time.Time) *domain.SagaInstance {
	return &domain.SagaInstance{ID: id, CartID: "c-" + id, UserID: "u1", Status: status, CurrentStep: step, UpdatedAt: updated}
}

func TestTimeoutMonitor_TimesOutStaleSagaAndQueuesCompensation(t *testing.T) {
	clock := &fakeClock{now: t0}
	repo := newStateRepo(
		saga("stale", domain.SagaStatusInProgress, domain.StepPayment, t0.Add(-6*time.Minute)),
		saga("stale-pending", domain.SagaStatusPending, domain.StepInit, t0.Add(-10*time.Minute)),
		saga("fresh", domain.SagaStatusInProgress, domain.StepInventory, t0.Add(-4*time.Minute)),
		saga("done", domain.SagaStatusCompleted, domain.StepOrderCreation, t0.Add(-time.Hour)),
		saga("compensating", domain.SagaStatusCompensating, domain.StepPayment, t0.Add(-time.Hour)),
	)
	m := NewTimeoutMonitor(repo, 5*time.Minute, time.Second, clock.Now)

	n, err := m.Tick(context.Background())
	if err != nil || n != 2 {
		t.Fatalf("Tick = %d, %v; want 2, nil", n, err)
	}
	for _, id := range []string{"stale", "stale-pending"} {
		got := repo.sagas[id]
		if got.Status != domain.SagaStatusTimedOut || !got.UpdatedAt.Equal(t0) {
			t.Errorf("%s = %s updated %v, want TIMED_OUT at the clock time", id, got.Status, got.UpdatedAt)
		}
	}
	for id, want := range map[string]domain.SagaStatus{
		"fresh": domain.SagaStatusInProgress, "done": domain.SagaStatusCompleted, "compensating": domain.SagaStatusCompensating,
	} {
		if repo.sagas[id].Status != want {
			t.Errorf("%s status = %s, want untouched %s", id, repo.sagas[id].Status, want)
		}
	}

	// Per saga: the release command and the status-changed event, both for the saga's user.
	var releases, changes int
	for _, e := range repo.events {
		if userHeader(t, e) != "u1" {
			t.Errorf("event %s lacks the saga's user", e.Topic)
		}
		var body map[string]any
		_ = json.Unmarshal(e.Payload, &body)
		switch e.Topic {
		case rabbitmq.CmdInventoryResourceRelease:
			releases++
			if body["reason"] != "SagaTimedOut" {
				t.Errorf("release reason = %v", body["reason"])
			}
		case rabbitmq.EvtOrderSagaStatusChanged:
			changes++
			if body["status"] != "TIMED_OUT" {
				t.Errorf("status event = %v, want TIMED_OUT", body["status"])
			}
		}
	}
	if releases != 2 || changes != 2 {
		t.Errorf("release commands = %d, status events = %d; want 2 and 2", releases, changes)
	}
}

func TestTimeoutMonitor_RepeatedTicksAreIdempotent(t *testing.T) {
	clock := &fakeClock{now: t0}
	repo := newStateRepo(saga("s", domain.SagaStatusInProgress, domain.StepInventory, t0.Add(-time.Hour)))
	m := NewTimeoutMonitor(repo, 5*time.Minute, time.Second, clock.Now)

	if n, _ := m.Tick(context.Background()); n != 1 {
		t.Fatalf("first tick = %d, want 1", n)
	}
	events := len(repo.events)
	clock.now = t0.Add(time.Hour)
	for i := 0; i < 3; i++ {
		if n, err := m.Tick(context.Background()); n != 0 || err != nil {
			t.Fatalf("repeat tick = %d, %v; want 0, nil", n, err)
		}
	}
	if len(repo.events) != events {
		t.Errorf("repeat ticks queued %d more events", len(repo.events)-events)
	}
}

// Another replica (or a late reply) got the saga between the listing and the
// lock: the re-check under the lock leaves it alone.
func TestTimeoutMonitor_RechecksUnderLock(t *testing.T) {
	clock := &fakeClock{now: t0}
	for name, current := range map[string]*domain.SagaInstance{
		"already timed out": saga("s", domain.SagaStatusTimedOut, domain.StepInventory, t0),
		"reply moved it on": saga("s", domain.SagaStatusInProgress, domain.StepPayment, t0.Add(-time.Minute)),
		"gone":              nil,
	} {
		t.Run(name, func(t *testing.T) {
			repo := newStateRepo()
			repo.listStale = func(context.Context, []domain.SagaStatus, time.Time, int) ([]string, error) {
				return []string{"s"}, nil
			}
			if current != nil {
				repo.sagas["s"] = current
			}
			m := NewTimeoutMonitor(repo, 5*time.Minute, time.Second, clock.Now)
			if n, err := m.Tick(context.Background()); n != 0 || err != nil {
				t.Fatalf("Tick = %d, %v; want 0, nil", n, err)
			}
			if len(repo.events) != 0 {
				t.Errorf("queued %d events, want none", len(repo.events))
			}
		})
	}
}

func TestTimeoutMonitor_ListUsesCutoffAndPendingStatuses(t *testing.T) {
	var gotCutoff time.Time
	var gotStatuses []domain.SagaStatus
	repo := &mockSagaRepository{listStale: func(_ context.Context, s []domain.SagaStatus, c time.Time, limit int) ([]string, error) {
		gotCutoff, gotStatuses = c, s
		return nil, nil
	}}
	m := NewTimeoutMonitor(repo, 2*time.Minute, time.Second, (&fakeClock{now: t0}).Now)
	if _, err := m.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !gotCutoff.Equal(t0.Add(-2*time.Minute)) || len(gotStatuses) != 2 {
		t.Errorf("cutoff = %v, statuses = %v", gotCutoff, gotStatuses)
	}
}

func TestNewTimeoutMonitor_Defaults(t *testing.T) {
	m := NewTimeoutMonitor(nil, 0, -1, time.Now)
	if m.timeout != DefaultSagaTimeout || m.interval != DefaultTimeoutInterval {
		t.Errorf("defaults = %v / %v", m.timeout, m.interval)
	}
	if DefaultSagaTimeout != 5*time.Minute {
		t.Errorf("default timeout = %v, want 5m", DefaultSagaTimeout)
	}
}

func TestTimeoutMonitor_Errors(t *testing.T) {
	clock := &fakeClock{now: t0}
	boom := errors.New("boom")

	t.Run("list fails", func(t *testing.T) {
		repo := &mockSagaRepository{listStale: func(context.Context, []domain.SagaStatus, time.Time, int) ([]string, error) { return nil, boom }}
		if n, err := NewTimeoutMonitor(repo, time.Minute, time.Second, clock.Now).Tick(context.Background()); !errors.Is(err, boom) || n != 0 {
			t.Fatalf("Tick = %d, %v", n, err)
		}
	})

	t.Run("one saga fails, the others are still timed out", func(t *testing.T) {
		repo := newStateRepo(
			saga("a", domain.SagaStatusInProgress, domain.StepInventory, t0.Add(-time.Hour)),
			saga("b", domain.SagaStatusInProgress, domain.StepInventory, t0.Add(-time.Hour)),
			saga("c", domain.SagaStatusInProgress, domain.StepInventory, t0.Add(-time.Hour)),
		)
		repo.listStale = func(context.Context, []domain.SagaStatus, time.Time, int) ([]string, error) {
			return []string{"a", "b", "c"}, nil
		}
		okUpdate := repo.update
		repo.update = func(ctx context.Context, s *domain.SagaInstance, ev []domain.OutboxEvent) error {
			if s.ID == "a" || s.ID == "b" {
				return boom
			}
			return okUpdate(ctx, s, ev)
		}
		n, err := NewTimeoutMonitor(repo, time.Minute, time.Second, clock.Now).Tick(context.Background())
		if !errors.Is(err, boom) || n != 1 {
			t.Fatalf("Tick = %d, %v; want 1, boom", n, err)
		}
		if repo.sagas["c"].Status != domain.SagaStatusTimedOut {
			t.Error("saga c was not timed out after earlier failures")
		}
	})

	t.Run("lock read fails", func(t *testing.T) {
		repo := newStateRepo()
		repo.listStale = func(context.Context, []domain.SagaStatus, time.Time, int) ([]string, error) {
			return []string{"s"}, nil
		}
		repo.get = func(context.Context, string) (*domain.SagaInstance, error) { return nil, boom }
		if _, err := NewTimeoutMonitor(repo, time.Minute, time.Second, clock.Now).Tick(context.Background()); !errors.Is(err, boom) {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestTimeoutMonitor_Run(t *testing.T) {
	clock := &fakeClock{now: t0}
	ticked := make(chan struct{}, 8)
	calls := 0
	repo := &mockSagaRepository{listStale: func(context.Context, []domain.SagaStatus, time.Time, int) ([]string, error) {
		calls++
		ticked <- struct{}{}
		switch calls {
		case 1:
			return nil, errors.New("db down") // logged, the loop goes on
		case 2:
			return []string{"s"}, nil // one saga timed out
		}
		return nil, nil
	}}
	repo.get = func(context.Context, string) (*domain.SagaInstance, error) {
		return saga("s", domain.SagaStatusInProgress, domain.StepInventory, t0.Add(-time.Hour)), nil
	}
	m := NewTimeoutMonitor(repo, time.Minute, time.Millisecond, clock.Now)

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	for i := 0; i < 3; i++ {
		select {
		case <-ticked:
		case <-time.After(5 * time.Second):
			t.Fatal("monitor did not tick")
		}
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("monitor did not stop with its context")
	}
}
