package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/pocv/internal/core/domain"
)

// The credit referral review SLA (gap-025-credit-referral-review-sla): the saga monitor reminds the
// operator once after about 4 working hours and rejects a held order that nobody reviewed after
// about 3 days, through the command a person uses.

func amsterdam(t *testing.T) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Amsterdam")
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestNewReviewSLA_Validates(t *testing.T) {
	ok := func(reminder, expire time.Duration, tz, start, end string) error {
		_, err := NewReviewSLA(reminder, expire, tz, start, end)
		return err
	}
	if err := ok(4*time.Hour, 72*time.Hour, "Europe/Amsterdam", "09:00", "17:00"); err != nil {
		t.Fatalf("valid SLA: %v", err)
	}
	for name, err := range map[string]error{
		"reminder zero":     ok(0, time.Hour, "UTC", "09:00", "17:00"),
		"reminder too long": ok(31*24*time.Hour, time.Hour, "UTC", "09:00", "17:00"),
		"expiry zero":       ok(time.Hour, 0, "UTC", "09:00", "17:00"),
		"unknown zone":      ok(time.Hour, time.Hour, "Mars/Olympus", "09:00", "17:00"),
		"bad start":         ok(time.Hour, time.Hour, "UTC", "9am", "17:00"),
		"bad end":           ok(time.Hour, time.Hour, "UTC", "09:00", "25:00"),
		"start after end":   ok(time.Hour, time.Hour, "UTC", "17:00", "09:00"),
		"start equals end":  ok(time.Hour, time.Hour, "UTC", "09:00", "09:00"),
	} {
		if err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
}

func TestDefaultReviewSLA_IsTheOwnersPolicy(t *testing.T) {
	sla := DefaultReviewSLA()
	built, err := NewReviewSLA(DefaultReviewReminderAfter, DefaultReviewExpireAfter, DefaultReviewTimezone, DefaultWorkdayStart, DefaultWorkdayEnd)
	if err != nil {
		t.Fatal(err)
	}
	if sla.startMin != built.startMin || sla.endMin != built.endMin || sla.loc.String() != built.loc.String() {
		t.Errorf("DefaultReviewSLA = %+v, differs from the default constants it documents: %+v", sla, built)
	}
	if !sla.Enabled() || sla.ReminderAfter != 4*time.Hour || sla.ExpireAfter != 72*time.Hour {
		t.Errorf("default SLA = %+v, want 4 working hours and 72h", sla)
	}
	if (ReviewSLA{}).Enabled() {
		t.Error("the zero ReviewSLA must enforce nothing")
	}
}

// Working time counts Monday to Friday 09:00-17:00 in the configured zone (Europe/Amsterdam by default).
func TestReviewSLA_ReminderDueCountsWorkingTime(t *testing.T) {
	loc := amsterdam(t)
	sla := DefaultReviewSLA()
	at := func(day, hour, min int) time.Time { return time.Date(2026, 3, day, hour, min, 0, 0, loc) }
	// 2026-03-03 is a Tuesday; 2026-03-06 a Friday; 2026-03-07 a Saturday.
	cases := []struct {
		name       string
		held, want time.Time
	}{
		{"inside the day", at(3, 10, 0), at(3, 14, 0)},
		{"the day ends first: the rest is counted next morning", at(3, 15, 0), at(4, 11, 0)},
		{"exactly at the end of the day", at(3, 13, 0), at(3, 17, 0)},
		{"before opening counts from opening", at(3, 7, 0), at(3, 13, 0)},
		{"after closing counts from the next opening", at(3, 18, 30), at(4, 13, 0)},
		{"Friday afternoon rolls over the weekend", at(6, 16, 0), at(9, 12, 0)},
		{"Saturday counts from Monday", at(7, 12, 0), at(9, 13, 0)},
		{"Sunday counts from Monday", at(8, 12, 0), at(9, 13, 0)},
		{"exactly at closing time counts from the next opening", at(3, 17, 0), at(4, 13, 0)},
		// DST starts Sunday 2026-03-29 (CET to CEST): working time is wall-clock, so the hour lost
		// overnight on the weekend changes nothing: 1h on Friday plus 3h from Monday 09:00 CEST.
		{"Friday afternoon over the spring DST weekend", at(27, 16, 0), at(30, 12, 0)},
	}
	for _, c := range cases {
		if got := sla.reminderDue(c.held.UTC()); !got.Equal(c.want) {
			t.Errorf("%s: held %s -> %s, want %s", c.name, c.held, got.In(loc), c.want)
		}
	}
}

// DST ends Sunday 2026-10-25 (CEST to CET): the extra hour on the weekend is not working time.
func TestReviewSLA_ReminderDueAcrossTheAutumnDSTChange(t *testing.T) {
	loc := amsterdam(t)
	sla := DefaultReviewSLA()
	held := time.Date(2026, 10, 23, 16, 0, 0, 0, loc) // Friday, CEST
	want := time.Date(2026, 10, 26, 12, 0, 0, 0, loc) // Monday, CET
	if got := sla.reminderDue(held.UTC()); !got.Equal(want) {
		t.Errorf("held %s -> %s, want %s", held, got.In(loc), want)
	}
}

// A reminder longer than the working day spans several days, skipping the weekend.
func TestReviewSLA_ReminderLongerThanTheWorkdaySpansDays(t *testing.T) {
	sla, err := NewReviewSLA(4*time.Hour, 72*time.Hour, "UTC", "09:00", "10:00")
	if err != nil {
		t.Fatal(err)
	}
	utc := func(day, hour, min int) time.Time { return time.Date(2026, 3, day, hour, min, 0, 0, time.UTC) }
	for name, c := range map[string]struct{ held, want time.Time }{
		"from opening: the fourth day closes it":   {utc(2, 9, 0), utc(5, 10, 0)},
		"mid-hour over the weekend":                {utc(5, 9, 30), utc(11, 9, 30)},
		"after closing starts at the next opening": {utc(2, 12, 0), utc(6, 10, 0)},
	} {
		if got := sla.reminderDue(c.held); !got.Equal(c.want) {
			t.Errorf("%s: held %s -> %s, want %s", name, c.held, got, c.want)
		}
	}
}

func TestReviewSLA_WorkingHoursFollowTheConfiguredZoneAndDay(t *testing.T) {
	// 08:00-12:00 in UTC: a 3h reminder held at 11:00 UTC on a Monday leaves 2h for Tuesday.
	sla, err := NewReviewSLA(3*time.Hour, 72*time.Hour, "UTC", "08:00", "12:00")
	if err != nil {
		t.Fatal(err)
	}
	held := time.Date(2026, 3, 2, 11, 0, 0, 0, time.UTC) // Monday
	if got, want := sla.reminderDue(held), time.Date(2026, 3, 3, 10, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("reminderDue = %s, want %s", got, want)
	}
}

const (
	heldSagaID   = "11111111-1111-1111-1111-111111111111"
	heldOrderID2 = "22222222-2222-2222-2222-222222222222"
)

// slaHeldSaga is a HELD saga held at heldAt, as handleOrderHeld leaves it.
func slaHeldSaga(id string, heldAt time.Time) *domain.SagaInstance {
	s := saga(id, domain.SagaStatusHeld, domain.StepOrderHold, heldAt)
	order := heldOrderID2
	s.OrderID = &order
	s.CreatedAt = heldAt.Add(-time.Minute)
	s.Payload = json.RawMessage(`{"customerId":"cust-1","creditReferral":{"reasons":["ARREARS"]}}`)
	s.History = appendHistory(nil, map[string]any{"at": heldAt, "event": domain.HistoryCreditReviewHeld, "orderId": order})
	return s
}

// slaRepo is a stateRepo that also lists its HELD sagas, in id order, like the real repository.
func slaRepo(sagas ...*domain.SagaInstance) *stateRepo {
	r := newStateRepo(sagas...)
	r.listHeld = func(_ context.Context, after string, limit int) ([]*domain.SagaInstance, error) {
		var out []*domain.SagaInstance
		for _, id := range sortedKeys(r.sagas) {
			if s := r.sagas[id]; s.Status == domain.SagaStatusHeld && id > after && len(out) < limit {
				cp := *s
				out = append(out, &cp)
			}
		}
		return out, nil
	}
	return r
}

func sortedKeys(m map[string]*domain.SagaInstance) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	for i := range keys {
		for j := i + 1; j < len(keys); j++ {
			if keys[j] < keys[i] {
				keys[i], keys[j] = keys[j], keys[i]
			}
		}
	}
	return keys
}

// capture sends slog's default logger to a buffer for the test.
func capture(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func slaMonitor(repo *stateRepo, clock *fakeClock) *TimeoutMonitor {
	return NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now, WithReviewSLA(DefaultReviewSLA()))
}

// Tuesday 2026-03-03 10:00 Amsterdam (09:00 UTC).
var slaHeldAt = time.Date(2026, 3, 3, 9, 0, 0, 0, time.UTC)

func TestReviewTick_RemindsOnceAfterFourWorkingHours(t *testing.T) {
	logs := capture(t)
	repo := slaRepo(slaHeldSaga("a", slaHeldAt))
	clock := &fakeClock{now: slaHeldAt.Add(3 * time.Hour)} // 13:00 Amsterdam: 3 working hours
	m := slaMonitor(repo, clock)

	if r, e, err := m.ReviewTick(context.Background()); err != nil || r != 0 || e != 0 {
		t.Fatalf("before the reminder: %d, %d, %v; want nothing", r, e, err)
	}

	clock.now = slaHeldAt.Add(4 * time.Hour) // 14:00 Amsterdam
	r, e, err := m.ReviewTick(context.Background())
	if err != nil || r != 1 || e != 0 {
		t.Fatalf("at the reminder: %d, %d, %v; want one reminder", r, e, err)
	}
	if len(repo.events) != 0 {
		t.Errorf("events = %v: the reminder is a log record, nothing is published", topics(repo.events))
	}
	for _, want := range []string{"level=WARN", `msg="` + domain.OperatorReminderLogMessage + `"`, "sagaId=a", "orderId=" + heldOrderID2, "customerId=cust-1", "ARREARS"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
	if got := repo.sagas["a"]; got.Status != domain.SagaStatusHeld || !hasHistoryEvent(historyEntries(got.History), domain.HistoryCreditReviewReminded) {
		t.Errorf("saga = %s %s, want HELD with the reminder recorded", got.Status, got.History)
	}

	// Later ticks, and a second replica, do not remind again.
	clock.now = slaHeldAt.Add(30 * time.Hour)
	if r, e, err := m.ReviewTick(context.Background()); err != nil || r != 0 || e != 0 {
		t.Fatalf("second tick: %d, %d, %v; want nothing", r, e, err)
	}
	if n := strings.Count(logs.String(), domain.OperatorReminderLogMessage); n != 1 {
		t.Errorf("the reminder was logged %d times, want once", n)
	}
}

func TestReviewTick_RejectsAnExpiredReviewOnceWithTheOperatorsCommand(t *testing.T) {
	logs := capture(t)
	repo := slaRepo(slaHeldSaga("a", slaHeldAt))
	clock := &fakeClock{now: slaHeldAt.Add(72 * time.Hour)}
	m := slaMonitor(repo, clock)

	r, e, err := m.ReviewTick(context.Background())
	if err != nil || r != 0 || e != 1 {
		t.Fatalf("ReviewTick = %d, %d, %v; want one expiry and no reminder (it is too late for one)", r, e, err)
	}
	if got := topics(repo.events); len(got) != 1 || got[0] != rabbitmq.CmdOrderManagementReview {
		t.Fatalf("events = %v, want cmd.order.management.review only", got)
	}
	cmd := decode(t, repo.events[0])
	ref := expiryRef(historyEntries(repo.sagas["a"].History))
	if len(ref) != 16 {
		t.Fatalf("mark ref = %q, want 16 hex characters", ref)
	}
	want := map[string]any{"orderId": heldOrderID2, "decision": "rejected", "reason": "review expired (ref " + ref + ")"}
	if fmt.Sprint(cmd) != fmt.Sprint(want) {
		t.Errorf("command = %v, want %v", cmd, want)
	}
	if strings.Contains(string(repo.events[0].Headers), "user") {
		t.Errorf("headers = %s: the system, not the customer, rejects", repo.events[0].Headers)
	}
	requireContract(t, "order-management.json", repo.events[0], "payload")
	got := repo.sagas["a"]
	if got.Status != domain.SagaStatusHeld {
		t.Errorf("status = %s: the saga stays HELD until Order Management answers", got.Status)
	}
	if !hasHistoryEvent(historyEntries(got.History), domain.HistoryCreditReviewExpiryRequested) {
		t.Errorf("history = %s, want the expiry request recorded", got.History)
	}
	if !strings.Contains(logs.String(), domain.OperatorExpiryLogMessage) {
		t.Errorf("no expiry log:\n%s", logs)
	}

	// Another tick or another replica queues nothing more.
	clock.now = clock.now.Add(30 * time.Minute) // within the re-send grace period
	if r, e, err := m.ReviewTick(context.Background()); err != nil || r != 0 || e != 0 || len(repo.events) != 1 {
		t.Fatalf("second tick: %d, %d, %v, %d events; want none", r, e, err, len(repo.events))
	}
}

func TestReviewTick_ReminderThenExpiry(t *testing.T) {
	repo := slaRepo(slaHeldSaga("a", slaHeldAt))
	clock := &fakeClock{now: slaHeldAt.Add(5 * time.Hour)}
	m := slaMonitor(repo, clock)
	if r, _, err := m.ReviewTick(context.Background()); err != nil || r != 1 {
		t.Fatalf("reminder: %d, %v", r, err)
	}
	clock.now = slaHeldAt.Add(71 * time.Hour)
	if r, e, err := m.ReviewTick(context.Background()); err != nil || r != 0 || e != 0 {
		t.Fatalf("before expiry: %d, %d, %v", r, e, err)
	}
	clock.now = slaHeldAt.Add(72*time.Hour + time.Second)
	if r, e, err := m.ReviewTick(context.Background()); err != nil || r != 0 || e != 1 {
		t.Fatalf("expiry: %d, %d, %v", r, e, err)
	}
	if len(repo.events) != 1 {
		t.Errorf("events = %d, want the one rejection", len(repo.events))
	}
}

// Two replicas that both listed the saga as due act once: the one that gets the row lock second
// re-reads the saga and finds the mark.
func TestReviewTick_TwoReplicasActOnce(t *testing.T) {
	for name, at := range map[string]time.Duration{"reminder": 5 * time.Hour, "expiry": 80 * time.Hour} {
		t.Run(name, func(t *testing.T) {
			repo := slaRepo(slaHeldSaga("a", slaHeldAt))
			clock := &fakeClock{now: slaHeldAt.Add(at)}
			// Replica B lists the saga before replica A has acted, then locks it after.
			stale := *repo.sagas["a"]
			a, b := slaMonitor(repo, clock), slaMonitor(repo, clock)
			if _, _, err := a.ReviewTick(context.Background()); err != nil {
				t.Fatal(err)
			}
			r, e, err := b.review(context.Background(), stale.ID)
			if err != nil || r != 0 || e != 0 {
				t.Fatalf("second replica: %d, %d, %v; want nothing", r, e, err)
			}
			if want := map[string]int{"reminder": 0, "expiry": 1}[name]; len(repo.events) != want {
				t.Errorf("events = %d, want %d", len(repo.events), want)
			}
		})
	}
}

// A decision that lands before the monitor takes the lock leaves nothing to do; one that lands
// after is Order Management's to settle (conflict), and the saga ignores the answer.
func TestReviewTick_LeavesASagaThatIsNoLongerHeld(t *testing.T) {
	repo := slaRepo(slaHeldSaga("a", slaHeldAt))
	clock := &fakeClock{now: slaHeldAt.Add(80 * time.Hour)}
	m := slaMonitor(repo, clock)
	// The operator's approval resumed the saga after the monitor listed it.
	repo.listHeld = func(context.Context, string, int) ([]*domain.SagaInstance, error) {
		listed := *repo.sagas["a"]
		resumed := *repo.sagas["a"]
		resumed.Status, resumed.CurrentStep = domain.SagaStatusInProgress, domain.StepInventory
		repo.sagas["a"] = &resumed
		return []*domain.SagaInstance{&listed}, nil
	}
	if r, e, err := m.ReviewTick(context.Background()); err != nil || r != 0 || e != 0 {
		t.Fatalf("ReviewTick = %d, %d, %v; want nothing", r, e, err)
	}
	if len(repo.events) != 0 || repo.sagas["a"].Status != domain.SagaStatusInProgress {
		t.Errorf("a resumed saga was touched: %s, %v", repo.sagas["a"].Status, topics(repo.events))
	}
}

func TestReviewTick_SkipsSagasThatAreNotDue(t *testing.T) {
	repo := slaRepo(
		slaHeldSaga("fresh", slaHeldAt),
		saga("running", domain.SagaStatusInProgress, domain.StepInventory, slaHeldAt.Add(-100*time.Hour)),
	)
	clock := &fakeClock{now: slaHeldAt.Add(time.Hour)}
	if r, e, err := slaMonitor(repo, clock).ReviewTick(context.Background()); err != nil || r != 0 || e != 0 {
		t.Fatalf("ReviewTick = %d, %d, %v", r, e, err)
	}
	if repo.locked != 0 {
		t.Errorf("%d saga(s) locked: a saga that is not due must not be locked", repo.locked)
	}
}

func TestReviewTick_WithoutAnSLAHeldSagasAreLeftAlone(t *testing.T) {
	repo := slaRepo(slaHeldSaga("a", slaHeldAt))
	clock := &fakeClock{now: slaHeldAt.Add(500 * time.Hour)}
	m := NewTimeoutMonitor(repo, repo, 5*time.Minute, time.Second, clock.Now)
	if r, e, err := m.ReviewTick(context.Background()); err != nil || r != 0 || e != 0 {
		t.Fatalf("ReviewTick = %d, %d, %v", r, e, err)
	}
	if n, err := m.Tick(context.Background()); err != nil || n != 0 {
		t.Fatalf("Tick = %d, %v: the timeout never touches a HELD saga", n, err)
	}
}

// A saga whose history has no usable hold time counts from its creation.
func TestHeldSince_FallsBackToCreation(t *testing.T) {
	created := slaHeldAt
	for _, history := range []string{``, `[{"event":"credit-review-held"}]`, `[{"event":"credit-review-held","at":"yesterday"}]`} {
		s := &domain.SagaInstance{CreatedAt: created, History: json.RawMessage(history)}
		if got := heldSince(s, historyEntries(s.History)); !got.Equal(created) {
			t.Errorf("history %q: heldSince = %s, want %s", history, got, created)
		}
	}
	// The newest hold entry wins.
	s := &domain.SagaInstance{History: json.RawMessage(`[{"event":"credit-review-held","at":"2026-03-03T09:00:00Z"},{"event":"credit-review-held","at":"2026-03-04T09:00:00Z"}]`)}
	if got, want := heldSince(s, historyEntries(s.History)), time.Date(2026, 3, 4, 9, 0, 0, 0, time.UTC); !got.Equal(want) {
		t.Errorf("heldSince = %s, want %s", got, want)
	}
}

func TestReviewTick_Errors(t *testing.T) {
	boom := errors.New("db down")
	due := &fakeClock{now: slaHeldAt.Add(80 * time.Hour)}

	t.Run("list fails", func(t *testing.T) {
		repo := slaRepo()
		repo.listHeld = func(context.Context, string, int) ([]*domain.SagaInstance, error) { return nil, boom }
		if _, _, err := slaMonitor(repo, due).ReviewTick(context.Background()); !errors.Is(err, boom) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("lock fails, the other sagas are still handled", func(t *testing.T) {
		repo := slaRepo(slaHeldSaga("a", slaHeldAt), slaHeldSaga("b", slaHeldAt))
		get := repo.get
		repo.get = func(ctx context.Context, id string) (*domain.SagaInstance, error) {
			if id == "a" {
				return nil, boom
			}
			return get(ctx, id)
		}
		r, e, err := slaMonitor(repo, due).ReviewTick(context.Background())
		if !errors.Is(err, boom) || r != 0 || e != 1 {
			t.Errorf("ReviewTick = %d, %d, %v; want the error and the other saga expired", r, e, err)
		}
	})
	t.Run("every saga fails: the first error is returned", func(t *testing.T) {
		repo := slaRepo(slaHeldSaga("a", slaHeldAt), slaHeldSaga("b", slaHeldAt))
		repo.get = func(_ context.Context, id string) (*domain.SagaInstance, error) { return nil, errors.New("lock " + id) }
		_, _, err := slaMonitor(repo, due).ReviewTick(context.Background())
		if err == nil || err.Error() != "lock a" {
			t.Errorf("err = %v, want the first (lock a)", err)
		}
	})
	for name, at := range map[string]time.Duration{"reminder": 5 * time.Hour, "expiry": 80 * time.Hour} {
		t.Run("update fails: "+name, func(t *testing.T) {
			repo := slaRepo(slaHeldSaga("a", slaHeldAt))
			repo.update = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return boom }
			clock := &fakeClock{now: slaHeldAt.Add(at)}
			if r, e, err := slaMonitor(repo, clock).ReviewTick(context.Background()); !errors.Is(err, boom) || r != 0 || e != 0 {
				t.Errorf("ReviewTick = %d, %d, %v", r, e, err)
			}
		})
	}
	t.Run("the entropy source fails: no mark, no command", func(t *testing.T) {
		broken := errors.New("no entropy")
		old := randRead
		randRead = func([]byte) (int, error) { return 0, broken }
		t.Cleanup(func() { randRead = old })
		repo := slaRepo(slaHeldSaga("a", slaHeldAt))
		r, e, err := slaMonitor(repo, due).ReviewTick(context.Background())
		if !errors.Is(err, broken) || r != 0 || e != 0 {
			t.Errorf("ReviewTick = %d, %d, %v; want the entropy error and no expiry", r, e, err)
		}
		if len(repo.events) != 0 || hasHistoryEvent(historyEntries(repo.sagas["a"].History), domain.HistoryCreditReviewExpiryRequested) {
			t.Errorf("a failed ref must queue nothing: events %v, history %s", repo.events, repo.sagas["a"].History)
		}
	})
	t.Run("a second page fails after the first was handled", func(t *testing.T) {
		repo := slaRepo()
		calls := 0
		repo.listHeld = func(_ context.Context, after string, limit int) ([]*domain.SagaInstance, error) {
			calls++
			if calls == 2 {
				return nil, boom
			}
			page := make([]*domain.SagaInstance, limit)
			for i := range page {
				page[i] = slaHeldSaga(fmt.Sprintf("%08d-0000-0000-0000-000000000000", i+1), slaHeldAt.Add(time.Hour))
			}
			return page, nil
		}
		if _, _, err := slaMonitor(repo, due).ReviewTick(context.Background()); !errors.Is(err, boom) {
			t.Errorf("err = %v", err)
		}
		if calls != 2 {
			t.Errorf("list called %d times, want 2 (a full page asks for the next)", calls)
		}
	})
}

// A HELD saga always has its order; one without cannot be rejected and is left alone.
func TestReviewTick_SkipsAHeldSagaWithoutAnOrder(t *testing.T) {
	s := slaHeldSaga("a", slaHeldAt)
	s.OrderID = nil
	repo := slaRepo(s)
	clock := &fakeClock{now: slaHeldAt.Add(80 * time.Hour)}
	if r, e, err := slaMonitor(repo, clock).ReviewTick(context.Background()); err != nil || r != 0 || e != 0 || len(repo.events) != 0 {
		t.Fatalf("ReviewTick = %d, %d, %v, %v", r, e, err, topics(repo.events))
	}
}

// The monitor's loop applies the SLA on every tick, logs its failures and goes on.
func TestTimeoutMonitor_RunAppliesTheReviewSLA(t *testing.T) {
	logs := capture(t)
	clock := &fakeClock{now: slaHeldAt.Add(80 * time.Hour)}
	repo := slaRepo(slaHeldSaga("a", slaHeldAt))
	var mu sync.Mutex
	calls := 0
	listHeld := repo.listHeld
	ticked := make(chan struct{}, 8)
	repo.listHeld = func(ctx context.Context, after string, limit int) ([]*domain.SagaInstance, error) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		ticked <- struct{}{}
		if calls == 1 {
			return nil, errors.New("db down")
		}
		return listHeld(ctx, after, limit)
	}
	m := slaMonitor(repo, clock)
	m.interval = time.Millisecond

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
	<-done
	mu.Lock()
	defer mu.Unlock()
	for _, want := range []string{"Credit review SLA tick failed", "Held credit reviews handled"} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("log lacks %q:\n%s", want, logs)
		}
	}
}

// The monitor's rejection comes back as Order Management's answer to the review command: it fails
// the saga with CREDIT_REVIEW_EXPIRED, where a person's rejection says CREDIT_REVIEW_REJECTED.
func TestHandleOrderReviewed_ExpiryRejectionFailsTheSagaAsExpired(t *testing.T) {
	heldHistory := appendHistory(nil, map[string]any{"at": slaHeldAt, "event": domain.HistoryCreditReviewHeld})
	requested := appendHistory(heldHistory, map[string]any{"at": slaHeldAt, "event": domain.HistoryCreditReviewExpiryRequested, "ref": "0123456789abcdef"})
	legacy := appendHistory(heldHistory, map[string]any{"at": slaHeldAt, "event": domain.HistoryCreditReviewExpiryRequested})
	cases := []struct {
		reason, wantReason, wantEvent string
		history                       json.RawMessage
	}{
		{domain.ExpiryReason("0123456789abcdef"), domain.CreditReviewExpired, "credit-review-expired", requested},
		// A mark without a ref (written before refs existed) matches neither the bare reason nor
		// the reason of an empty ref: no expiry is ever classified from it.
		{domain.ReviewExpiredReason, domain.CreditReviewRejected, "credit-review-rejected", legacy},
		{domain.ExpiryReason(""), domain.CreditReviewRejected, "credit-review-rejected", legacy},
		// The race: an operator types the monitor's bare reason after the mark was written.
		{domain.ReviewExpiredReason, domain.CreditReviewRejected, "credit-review-rejected", requested},
		// ... or a reason with a ref that is not the mark's.
		{domain.ExpiryReason("ffffffffffffffff"), domain.CreditReviewRejected, "credit-review-rejected", requested},
		{"", domain.CreditReviewRejected, "credit-review-rejected", heldHistory},
		{"not creditworthy", domain.CreditReviewRejected, "credit-review-rejected", requested},
		// An operator who types the monitor's reason is still an operator: the monitor never asked.
		{domain.ReviewExpiredReason, domain.CreditReviewRejected, "credit-review-rejected", heldHistory},
	}
	for _, c := range cases {
		s := slaHeldSaga("saga-1", slaHeldAt)
		s.History = c.history
		var got *domain.SagaInstance
		var events []domain.OutboxEvent
		repo := &mockSagaRepository{
			get: func(context.Context, string) (*domain.SagaInstance, error) { cp := *s; return &cp, nil },
			update: func(_ context.Context, sg *domain.SagaInstance, e []domain.OutboxEvent) error {
				got, events = sg, e
				return nil
			},
		}
		if err := NewSagaUseCase(repo, repo, nil).HandleOrderReviewed(context.Background(), "saga-1", heldOrderID2, "rejected", "applied", c.reason); err != nil {
			t.Fatal(err)
		}
		if got.Status != domain.SagaStatusFailed || got.FailureReason() != c.wantReason {
			t.Errorf("reason %q: saga = %s / %s, want FAILED / %s", c.reason, got.Status, got.FailureReason(), c.wantReason)
		}
		if h := historyEvents(t, got); h[len(h)-1]["event"] != c.wantEvent {
			t.Errorf("reason %q: history = %v, want %s", c.reason, h, c.wantEvent)
		}
		if len(events) != 1 || decode(t, events[0])["reason"] != c.wantReason {
			t.Errorf("reason %q: events = %v, want one status event carrying %s", c.reason, topics(events), c.wantReason)
		}
	}
}

// An operator's rejection that Order Management applied first wins: the expiry's own answer
// (already_applied, reason "review expired") finds the saga FAILED and is ignored.
func TestHandleOrderReviewed_ExpiryAnswerAfterAnOperatorDecisionIsIgnored(t *testing.T) {
	s := slaHeldSaga("saga-1", slaHeldAt)
	s.Status = domain.SagaStatusFailed
	repo := &mockSagaRepository{get: func(context.Context, string) (*domain.SagaInstance, error) { cp := *s; return &cp, nil },
		update: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
			t.Error("a FAILED saga must not be written")
			return nil
		}}
	if err := NewSagaUseCase(repo, repo, nil).HandleOrderReviewed(context.Background(), "saga-1", heldOrderID2, "rejected", "already_applied", domain.ReviewExpiredReason); err != nil {
		t.Fatal(err)
	}
}

// The expiry command is re-sent when the saga is still HELD ResendAfter after it, at most
// MaxResends times; then one ERROR; then nothing more.
func TestReviewTick_ResendsAnUnansweredExpiryThenAlertsOnce(t *testing.T) {
	logs := capture(t)
	repo := slaRepo(slaHeldSaga("a", slaHeldAt))
	clock := &fakeClock{now: slaHeldAt.Add(72 * time.Hour)}
	m := slaMonitor(repo, clock)
	tick := func(step string, wantEvents int) {
		t.Helper()
		if r, e, err := m.ReviewTick(context.Background()); err != nil || r != 0 || e != 0 {
			t.Fatalf("%s: ReviewTick = %d, %d, %v", step, r, e, err)
		}
		if len(repo.events) != wantEvents {
			t.Fatalf("%s: %d commands, want %d", step, len(repo.events), wantEvents)
		}
	}
	if _, e, err := m.ReviewTick(context.Background()); err != nil || e != 1 {
		t.Fatalf("expiry: %d, %v", e, err)
	}
	clock.now = clock.now.Add(59 * time.Minute)
	tick("before the grace period", 1)
	for i := 1; i <= DefaultExpiryMaxResends; i++ {
		clock.now = clock.now.Add(time.Hour)
		tick("re-send", 1+i)
		clock.now = clock.now.Add(59 * time.Minute)
		tick("within the grace period after a re-send", 1+i)
	}
	if strings.Count(logs.String(), domain.OperatorExpiryResentLogMessage) != DefaultExpiryMaxResends {
		t.Errorf("re-send logs:\n%s", logs)
	}
	if strings.Contains(logs.String(), domain.OperatorExpiryStuckLogMessage) {
		t.Errorf("stuck alert before the re-sends ran out:\n%s", logs)
	}
	for _, ev := range repo.events {
		if got := decode(t, ev); got["reason"] != domain.ExpiryReason(expiryRef(historyEntries(repo.sagas["a"].History))) || got["decision"] != "rejected" {
			t.Errorf("re-sent command = %v", got)
		}
	}
	clock.now = clock.now.Add(time.Minute)
	tick("alert", 1+DefaultExpiryMaxResends)
	if strings.Count(logs.String(), domain.OperatorExpiryStuckLogMessage) != 1 {
		t.Errorf("want one stuck alert:\n%s", logs)
	}
	clock.now = clock.now.Add(240 * time.Hour)
	tick("after the alert", 1+DefaultExpiryMaxResends)
	// The alert is once: a later tick must neither log nor record it again.
	if n := strings.Count(logs.String(), domain.OperatorExpiryStuckLogMessage); n != 1 {
		t.Errorf("after the alert: %d stuck alerts, want 1:\n%s", n, logs)
	}
	got := repo.sagas["a"]
	if n := countHistoryEvents(historyEntries(got.History), domain.HistoryCreditReviewExpiryStuck); got.Status != domain.SagaStatusHeld || n != 1 {
		t.Errorf("saga = %s, %d stuck entries, want HELD and 1: %s", got.Status, n, got.History)
	}
}

// A mark without a readable time falls back to the saga's creation: the re-send is due at once.
func TestReviewTick_ExpiryMarkWithoutATimeIsResent(t *testing.T) {
	s := slaHeldSaga("a", slaHeldAt)
	s.History = appendHistory(s.History, map[string]any{"at": "garbage", "event": domain.HistoryCreditReviewExpiryRequested})
	repo := slaRepo(s)
	m := slaMonitor(repo, &fakeClock{now: slaHeldAt.Add(80 * time.Hour)})
	if _, _, err := m.ReviewTick(context.Background()); err != nil || len(repo.events) != 1 {
		t.Fatalf("err %v, %d commands, want the re-send", err, len(repo.events))
	}
}

func TestReviewTick_ResendAndAlertFailuresAreReturned(t *testing.T) {
	boom := errors.New("db down")
	for _, resends := range []int{0, DefaultExpiryMaxResends} {
		s := slaHeldSaga("a", slaHeldAt)
		s.History = appendHistory(s.History, map[string]any{"at": slaHeldAt.Add(72 * time.Hour), "event": domain.HistoryCreditReviewExpiryRequested})
		for i := 0; i < resends; i++ {
			s.History = appendHistory(s.History, map[string]any{"at": slaHeldAt.Add(73 * time.Hour), "event": domain.HistoryCreditReviewExpiryResent})
		}
		repo := slaRepo(s)
		repo.update = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return boom }
		m := slaMonitor(repo, &fakeClock{now: slaHeldAt.Add(90 * time.Hour)})
		if _, _, err := m.ReviewTick(context.Background()); !errors.Is(err, boom) {
			t.Errorf("resends %d: err = %v, want %v", resends, err, boom)
		}
	}
}

func TestNewExpiryRef(t *testing.T) {
	a, err := newExpiryRef()
	if err != nil || len(a) != 16 {
		t.Fatalf("newExpiryRef = %q, %v", a, err)
	}
	if b, _ := newExpiryRef(); a == b {
		t.Errorf("two refs are equal: %s", a)
	}
}

func TestExpiryRef(t *testing.T) {
	marked := appendHistory(nil, map[string]any{"event": domain.HistoryCreditReviewExpiryRequested, "ref": "r1"})
	if got := expiryRef(historyEntries(marked)); got != "r1" {
		t.Errorf("expiryRef = %q, want r1", got)
	}
	if got := expiryRef(historyEntries(nil)); got != "" {
		t.Errorf("expiryRef without a mark = %q, want empty", got)
	}
}
