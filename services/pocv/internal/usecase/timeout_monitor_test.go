package usecase

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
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
	)
	m := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now)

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
		"fresh": domain.SagaStatusInProgress, "done": domain.SagaStatusCompleted,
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

// The release and the status event are queued for every step; cmd.payment.void only where an
// authorisation may exist (PAYMENT, ORDER_CREATION), in the same transaction, with the saga's
// user and the late-authorisation payload.
func TestTimeoutMonitor_VoidsPaymentOnlyWhereAuthorisationMayExist(t *testing.T) {
	cases := []struct {
		step     domain.SagaStep
		wantVoid bool
	}{
		{domain.StepInit, false},
		{domain.StepInventory, false},
		{domain.StepPayment, true},
		{domain.StepOrderCreation, true},
	}
	for _, c := range cases {
		t.Run(string(c.step), func(t *testing.T) {
			clock := &fakeClock{now: t0}
			repo := newStateRepo(saga("s", domain.SagaStatusInProgress, c.step, t0.Add(-time.Hour)))
			m := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now)
			if n, err := m.Tick(context.Background()); err != nil || n != 1 {
				t.Fatalf("Tick = %d, %v; want 1, nil", n, err)
			}
			if repo.sagas["s"].Status != domain.SagaStatusTimedOut {
				t.Errorf("status = %s, want TIMED_OUT (a void never changes the saga)", repo.sagas["s"].Status)
			}
			var topics []string
			for _, e := range repo.events {
				topics = append(topics, e.Topic)
				if e.Topic != rabbitmq.CmdPaymentVoid {
					continue
				}
				if userHeader(t, e) != "u1" {
					t.Errorf("void lacks the saga's user")
				}
				var body map[string]any
				_ = json.Unmarshal(e.Payload, &body)
				if len(body) != 2 || body["sagaId"] != "s" || body["reason"] != "SagaTimedOut" {
					t.Errorf("void payload = %v", body)
				}
			}
			want := []string{rabbitmq.CmdInventoryResourceRelease, rabbitmq.EvtOrderSagaStatusChanged}
			if c.wantVoid {
				want = []string{rabbitmq.CmdInventoryResourceRelease, rabbitmq.CmdPaymentVoid, rabbitmq.EvtOrderSagaStatusChanged}
			}
			if !reflect.DeepEqual(topics, want) {
				t.Errorf("events = %v, want %v", topics, want)
			}
		})
	}
}

// The release, the void and the status change are handed to ONE Update (the repository stores
// them with the saga row in one transaction): when it fails nothing is recorded.
func TestTimeoutMonitor_VoidIsAtomicWithTheRelease(t *testing.T) {
	clock := &fakeClock{now: t0}
	repo := newStateRepo(saga("s", domain.SagaStatusInProgress, domain.StepOrderCreation, t0.Add(-time.Hour)))
	var updates [][]string
	repo.update = func(_ context.Context, _ *domain.SagaInstance, ev []domain.OutboxEvent) error {
		var topics []string
		for _, e := range ev {
			topics = append(topics, e.Topic)
		}
		updates = append(updates, topics)
		return errors.New("db down")
	}
	m := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now)
	if _, err := m.Tick(context.Background()); err == nil {
		t.Fatal("want the update error")
	}
	want := [][]string{{rabbitmq.CmdInventoryResourceRelease, rabbitmq.CmdPaymentVoid, rabbitmq.EvtOrderSagaStatusChanged}}
	if !reflect.DeepEqual(updates, want) {
		t.Errorf("updates = %v, want one update with release, void and status", updates)
	}
	if len(repo.events) != 0 || repo.sagas["s"].Status != domain.SagaStatusInProgress {
		t.Errorf("events = %d, status = %s; want nothing recorded", len(repo.events), repo.sagas["s"].Status)
	}
}

func TestTimeoutMonitor_RepeatedTicksAreIdempotent(t *testing.T) {
	clock := &fakeClock{now: t0}
	repo := newStateRepo(saga("s", domain.SagaStatusInProgress, domain.StepInventory, t0.Add(-time.Hour)))
	m := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now)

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
		"finished long ago": saga("s", domain.SagaStatusFailed, domain.StepInventory, t0.Add(-time.Hour)),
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
			m := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now)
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
	m := NewTimeoutMonitor(repo, repo, 2*time.Minute, time.Second, (&fakeClock{now: t0}).Now)
	if _, err := m.Tick(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !gotCutoff.Equal(t0.Add(-2*time.Minute)) || len(gotStatuses) != 3 {
		t.Errorf("cutoff = %v, statuses = %v", gotCutoff, gotStatuses)
	}
}

func TestNewTimeoutMonitor_Defaults(t *testing.T) {
	m := NewTimeoutMonitor(nil, nil, 0, -1, time.Now)
	if m.timeout != DefaultSagaTimeout || m.interval != DefaultTimeoutInterval || m.maxAttempts != 3 {
		t.Errorf("defaults = %v / %v / %d", m.timeout, m.interval, m.maxAttempts)
	}
	if got := NewTimeoutMonitor(nil, nil, 0, 0, time.Now, WithCompensationMaxAttempts(0)).maxAttempts; got != DefaultCompensationMaxAttempts {
		t.Errorf("non-positive max attempts = %d, want the default", got)
	}
	if got := NewTimeoutMonitor(nil, nil, 0, 0, time.Now, WithCompensationMaxAttempts(7)).maxAttempts; got != 7 {
		t.Errorf("max attempts = %d, want 7", got)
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
		if n, err := NewTimeoutMonitor(repo, repo, time.Minute, time.Second, clock.Now).Tick(context.Background()); !errors.Is(err, boom) || n != 0 {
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
		n, err := NewTimeoutMonitor(repo, repo, time.Minute, time.Second, clock.Now).Tick(context.Background())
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
		if _, err := NewTimeoutMonitor(repo, repo, time.Minute, time.Second, clock.Now).Tick(context.Background()); !errors.Is(err, boom) {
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
	m := NewTimeoutMonitor(repo, repo, time.Minute, time.Millisecond, clock.Now)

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

// A COMPENSATING saga whose release confirmation is lost has the release
// re-sent once per timeout (each attempt bumps updated_at, so the next waits a
// full timeout), and after the limit it is FAILED with a status event.
func TestTimeoutMonitor_CompensatingResendsThenFails(t *testing.T) {
	clock := &fakeClock{now: t0}
	repo := newStateRepo(saga("s", domain.SagaStatusCompensating, domain.StepPayment, t0.Add(-time.Hour)))
	m := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now, WithCompensationMaxAttempts(2))
	ctx := context.Background()
	logs := captureLogs(t)

	for attempt := 1; attempt <= 2; attempt++ {
		before := len(repo.events)
		if n, err := m.Tick(ctx); n != 1 || err != nil {
			t.Fatalf("attempt %d: Tick = %d, %v; want 1, nil", attempt, n, err)
		}
		got := repo.sagas["s"]
		if got.Status != domain.SagaStatusCompensating || got.CompensationAttempts != attempt || !got.UpdatedAt.Equal(clock.now) {
			t.Fatalf("attempt %d: saga = %s attempts %d updated %v", attempt, got.Status, got.CompensationAttempts, got.UpdatedAt)
		}
		if len(repo.events) != before+1 || repo.events[before].Topic != rabbitmq.CmdInventoryResourceRelease {
			t.Fatalf("attempt %d: want exactly one release command, got %+v", attempt, repo.events[before:])
		}
		if userHeader(t, repo.events[before]) != "u1" {
			t.Error("re-sent release lacks the saga's user")
		}
		var body map[string]any
		_ = json.Unmarshal(repo.events[before].Payload, &body)
		if body["sagaId"] != "s" || body["reason"] != "CompensationRetry" || body["attempt"] != float64(attempt) {
			t.Errorf("release payload = %v", body)
		}

		// Not stale yet: the next tick, still inside the timeout, leaves it alone.
		clock.now = clock.now.Add(4 * time.Minute)
		if n, _ := m.Tick(ctx); n != 0 {
			t.Fatalf("attempt %d: tick inside the timeout acted on %d sagas", attempt, n)
		}
		clock.now = clock.now.Add(2 * time.Minute)
	}

	before := len(repo.events)
	if n, err := m.Tick(ctx); n != 1 || err != nil {
		t.Fatalf("final Tick = %d, %v; want 1, nil", n, err)
	}
	if got := repo.sagas["s"]; got.Status != domain.SagaStatusFailed || got.CompensationAttempts != 2 {
		t.Fatalf("saga = %s attempts %d, want FAILED after 2 re-sends", got.Status, got.CompensationAttempts)
	}
	ev := repo.events[before:]
	if len(ev) != 1 || ev[0].Topic != rabbitmq.EvtOrderSagaStatusChanged {
		t.Fatalf("want one status event, got %+v", ev)
	}
	var body map[string]any
	_ = json.Unmarshal(ev[0].Payload, &body)
	if body["status"] != "FAILED" || body["sagaId"] != "s" {
		t.Errorf("status event = %v", body)
	}

	// The Error log carries what an operator needs to release by hand.
	var found bool
	for _, rec := range logs() {
		if rec["level"] == "ERROR" && rec["reason"] == "CompensationTimedOut" {
			found = true
			if rec["sagaId"] != "s" || rec["cartId"] != "c-s" || rec["userId"] != "u1" {
				t.Errorf("error log = %v, want sagaId s, cartId c-s, userId u1", rec)
			}
		}
	}
	if !found {
		t.Error("no CompensationTimedOut Error log")
	}

	// FAILED is terminal: later ticks do nothing.
	clock.now = clock.now.Add(time.Hour)
	if n, _ := m.Tick(ctx); n != 0 || len(repo.events) != before+1 {
		t.Errorf("tick after FAILED acted on %d sagas / %d new events", n, len(repo.events)-before-1)
	}
}

// A released reply that arrives while the monitor retries completes the saga;
// one that arrives after FAILED is ignored (HandleInventoryReleased is a no-op
// for any status but COMPENSATING), see saga_lifecycle_test.
func TestTimeoutMonitor_CompensatingRechecksUnderLockAndSurfacesErrors(t *testing.T) {
	clock := &fakeClock{now: t0}
	boom := errors.New("boom")

	t.Run("fresh compensating saga is left alone", func(t *testing.T) {
		repo := newStateRepo(saga("s", domain.SagaStatusCompensating, domain.StepPayment, t0.Add(-time.Minute)))
		repo.listStale = func(context.Context, []domain.SagaStatus, time.Time, int) ([]string, error) {
			return []string{"s"}, nil
		}
		if n, err := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now).Tick(context.Background()); n != 0 || err != nil || len(repo.events) != 0 {
			t.Fatalf("Tick = %d, %v, events %d", n, err, len(repo.events))
		}
	})

	t.Run("update fails for a re-send and for the final failure", func(t *testing.T) {
		for _, attempts := range []int{0, 3} {
			s := saga("s", domain.SagaStatusCompensating, domain.StepPayment, t0.Add(-time.Hour))
			s.CompensationAttempts = attempts
			repo := newStateRepo(s)
			repo.update = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return boom }
			n, err := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now).Tick(context.Background())
			if !errors.Is(err, boom) || n != 0 {
				t.Fatalf("attempts %d: Tick = %d, %v; want 0, boom", attempts, n, err)
			}
		}
	})
}

// The FAILED event of a compensation that timed out carries the reason the compensation was
// started for (like the one after a confirmed release); without one in the history it carries none.
func TestTimeoutMonitor_CompensationTimeoutFailedEventCarriesReason(t *testing.T) {
	for name, tc := range map[string]struct {
		history string
		want    string
	}{
		"declined":   {`[{"event":"payment-failed","reason":"PAYMENT_FAILED"}]`, "PAYMENT_FAILED"},
		"not tried":  {`[{"event":"payment-failed","reason":"PAYMENT_NOT_ATTEMPTED"}]`, "PAYMENT_NOT_ATTEMPTED"},
		"no history": {``, ""},
	} {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{now: t0}
			s := saga("s", domain.SagaStatusCompensating, domain.StepPayment, t0.Add(-time.Hour))
			if tc.history != "" {
				s.History = json.RawMessage(tc.history)
			}
			repo := newStateRepo(s)
			m := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now, WithCompensationMaxAttempts(1))
			for i := 0; i < 2; i++ { // one re-send, then the limit is reached
				if n, err := m.Tick(context.Background()); n != 1 || err != nil {
					t.Fatalf("Tick %d = %d, %v", i, n, err)
				}
				clock.now = clock.now.Add(6 * time.Minute)
			}
			repo.events = repo.events[1:] // drop the re-sent release: only the FAILED status event is left
			if repo.sagas["s"].Status != domain.SagaStatusFailed {
				t.Fatalf("status = %s, want FAILED", repo.sagas["s"].Status)
			}
			reason, ok := statusEventReason(t, repo.events)
			if reason != tc.want || ok != (tc.want != "") {
				t.Errorf("FAILED event reason = %q (present %v), want %q", reason, ok, tc.want)
			}
		})
	}
}
