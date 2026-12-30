package publisher_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/adapter/publisher"
	"tmf/services/assurance/internal/adapter/repository"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/core/ports"
	"tmf/services/assurance/internal/usecase"
)

var now = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)

type flow struct {
	db *gorm.DB
	uc *usecase.Service
}

func newFlow(t *testing.T) flow {
	t.Helper()
	db := newDB(t)
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(),
		usecase.WithClock(func() time.Time { return now }))
	return flow{db: db, uc: uc}
}

func (f flow) outbox(t *testing.T) []repository.OutboxEventModel {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, f.db.Order("created_at, id").Find(&rows).Error)
	return rows
}

// userCtx is a request context as the HTTP middleware builds it.
func userCtx() context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	return context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")
}

func failedOrder() domain.TicketRequest {
	r, err := domain.FailedServiceOrder{ID: "so-1", ExternalID: "po-1", SagaID: "saga-1", CustomerID: "cust-1", Reason: "no capacity"}.Request()
	if err != nil {
		panic(err)
	}
	return r
}

func TestCreatedAndResolvedEventsCarryTheTicketAndItsContext(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()

	tk, created, err := f.uc.OpenTicket(ctx, failedOrder())
	require.NoError(t, err)
	require.True(t, created)
	rows := f.outbox(t)
	require.Len(t, rows, 1)
	assert.Equal(t, domain.EvtTicketCreated, rows[0].RoutingKey)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{"troubleTicket":{"id":"`+tk.ID+`","name":"Fulfilment fallout: service order so-1 failed",
		"description":"Service order so-1 of product order po-1 failed: no capacity","severity":"major","ticketType":"fulfilmentFallout",
		"source":"serviceOrderFailed","status":"acknowledged","orderId":"po-1","serviceOrderId":"so-1","sagaId":"saga-1","customerId":"cust-1",
		"creationDate":"2026-12-28T09:00:00Z","expectedResolutionDate":"2026-12-28T13:00:00Z","statusChangeDate":"2026-12-28T09:00:00Z",
		"relatedEntity":[{"id":"po-1","role":"productOrder","@referredType":"ProductOrder"},{"id":"so-1","role":"serviceOrder","@referredType":"ServiceOrder"}]}}`,
		string(rows[0].Payload))

	// A repeated event, and a move that is not a resolution, record nothing.
	_, created, err = f.uc.OpenTicket(ctx, failedOrder())
	require.NoError(t, err)
	assert.False(t, created)
	_, err = f.uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusInProgress})
	require.NoError(t, err)
	require.Len(t, f.outbox(t), 1)

	_, err = f.uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "retried by hand", ResolutionCode: "retry"})
	require.NoError(t, err)
	_, err = f.uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "again"})
	require.NoError(t, err)
	_, err = f.uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusClosed})
	require.NoError(t, err)

	rows = f.outbox(t)
	require.Len(t, rows, 2, "the repeated resolution and the closing record nothing")
	assert.Equal(t, domain.EvtTicketResolved, rows[1].RoutingKey)
	assert.JSONEq(t, `{"troubleTicket":{"id":"`+tk.ID+`","name":"Fulfilment fallout: service order so-1 failed",
		"description":"Service order so-1 of product order po-1 failed: no capacity","severity":"major","ticketType":"fulfilmentFallout",
		"source":"serviceOrderFailed","status":"resolved","resolution":"retried by hand","resolutionCode":"retry",
		"orderId":"po-1","serviceOrderId":"so-1","sagaId":"saga-1","customerId":"cust-1",
		"creationDate":"2026-12-28T09:00:00Z","expectedResolutionDate":"2026-12-28T13:00:00Z","statusChangeDate":"2026-12-28T09:00:00Z","resolutionDate":"2026-12-28T09:00:00Z",
		"relatedEntity":[{"id":"po-1","role":"productOrder","@referredType":"ProductOrder"},{"id":"so-1","role":"serviceOrder","@referredType":"ServiceOrder"}]}}`,
		string(rows[1].Payload))
}

func TestAManualTicketWithoutOrdersHasNoRelatedEntity(t *testing.T) {
	f := newFlow(t)
	_, _, err := f.uc.OpenTicket(context.Background(), domain.TicketRequest{
		Name: "x", Severity: domain.SeverityMinor, TicketType: domain.TypeGeneral, Source: domain.SourceManual,
	})
	require.NoError(t, err)

	rows := f.outbox(t)
	require.Len(t, rows, 1)
	assert.JSONEq(t, `{}`, string(rows[0].Headers), "no user or correlation id")
	assert.NotContains(t, string(rows[0].Payload), "relatedEntity")
}

func TestPublishNeedsATransaction(t *testing.T) {
	tk := domain.NewTicket(failedOrder(), now)
	assert.ErrorIs(t, publisher.NewOutboxPublisher().PublishCreated(context.Background(), tk), repository.ErrNoTransaction)
	assert.ErrorIs(t, publisher.NewOutboxPublisher().PublishResolved(context.Background(), tk), repository.ErrNoTransaction)
	assert.ErrorIs(t, publisher.NewOutboxPublisher().PublishSLABreached(context.Background(), tk), repository.ErrNoTransaction)
}

func TestAnEventThatCannotBeWrittenRollsTheTicketBack(t *testing.T) {
	f := newFlow(t)
	require.NoError(t, f.db.Exec("ALTER TABLE outbox_events ADD CONSTRAINT never CHECK (false) NOT VALID").Error)

	_, _, err := f.uc.OpenTicket(context.Background(), failedOrder())

	require.Error(t, err)
	var n int64
	require.NoError(t, f.db.Table("trouble_tickets").Count(&n).Error)
	assert.Zero(t, n, "no ticket without its event")
}

// gatedPublisher holds a transaction inside PublishResolved (after the status was saved, before the
// commit) until the test releases it, so the test decides when the row lock is let go.
type gatedPublisher struct {
	*publisher.OutboxPublisher
	entered chan struct{}
	release chan struct{}
}

func (g gatedPublisher) PublishResolved(ctx context.Context, t domain.Ticket) error {
	g.entered <- struct{}{}
	select {
	case <-g.release:
	case <-time.After(30 * time.Second):
		return errors.New("the test never released the gate")
	}
	return g.OutboxPublisher.PublishResolved(ctx, t)
}

// lockWaiters is the number of backends of the test database waiting for a lock.
func lockWaiters(t *testing.T, db *gorm.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&n).Error)
	return n
}

// Two resolutions of one ticket take turns on its row lock: the second is seen to wait for the
// first (pg_stat_activity, no sleeping on a guess), then finds the ticket resolved and records
// nothing, so the resolution is announced once.
func TestRacingResolutionsRecordOneEvent(t *testing.T) {
	db := newDB(t)
	gate := gatedPublisher{OutboxPublisher: publisher.NewOutboxPublisher(), entered: make(chan struct{}, 2), release: make(chan struct{})}
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), gate)
	tk, _, err := uc.OpenTicket(context.Background(), failedOrder())
	require.NoError(t, err)
	resolve := func() chan error {
		done := make(chan error, 1)
		go func() {
			_, err := uc.Transition(context.Background(), domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "fixed"})
			done <- err
		}()
		return done
	}

	first := resolve()
	select {
	case <-gate.entered:
	case <-time.After(30 * time.Second):
		t.Fatal("the first resolution never reached the event")
	}
	second := resolve()
	deadline := time.Now().Add(30 * time.Second)
	for lockWaiters(t, db) != 1 {
		if time.Now().After(deadline) {
			close(gate.release)
			t.Fatal("the second resolution never waited for the ticket's row lock")
		}
		time.Sleep(5 * time.Millisecond)
	}
	close(gate.release)
	require.NoError(t, <-first)
	require.NoError(t, <-second)

	var n int64
	require.NoError(t, db.Table("outbox_events").Where("routing_key = ?", domain.EvtTicketResolved).Count(&n).Error)
	assert.EqualValues(t, 1, n)
	assert.Len(t, gate.entered, 0, "the second resolution never reached the event")
}

// slaFlow is a service whose clock the test moves and whose rule gives a ticket an hour.
func slaFlow(t *testing.T) (flow, *time.Time) {
	t.Helper()
	db := newDB(t)
	clock := now
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(),
		usecase.WithClock(func() time.Time { return clock }), usecase.WithSLARules(domain.SLARules{"major/*": time.Hour}))
	return flow{db: db, uc: uc}, &clock
}

func (f flow) breachEvents(t *testing.T) []repository.OutboxEventModel {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, f.db.Where("routing_key = ?", domain.EvtTicketSLABreached).Order("created_at, id").Find(&rows).Error)
	return rows
}

func TestBreachEventCarriesTheTicketAndItsDueDateAndIsPublishedOnce(t *testing.T) {
	f, clock := slaFlow(t)
	ctx := userCtx()
	tk, _, err := f.uc.OpenTicket(ctx, failedOrder())
	require.NoError(t, err)

	n, err := f.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "not due yet")
	require.Empty(t, f.breachEvents(t))

	*clock = now.Add(time.Hour + time.Minute)
	n, err = f.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	rows := f.breachEvents(t)
	require.Len(t, rows, 1)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{"troubleTicket":{"id":"`+tk.ID+`","name":"Fulfilment fallout: service order so-1 failed",
		"description":"Service order so-1 of product order po-1 failed: no capacity","severity":"major","ticketType":"fulfilmentFallout",
		"source":"serviceOrderFailed","status":"acknowledged","orderId":"po-1","serviceOrderId":"so-1","sagaId":"saga-1","customerId":"cust-1",
		"creationDate":"2026-12-28T09:00:00Z","statusChangeDate":"2026-12-28T09:00:00Z",
		"expectedResolutionDate":"2026-12-28T10:00:00Z","slaBreachDate":"2026-12-28T10:01:00Z",
		"relatedEntity":[{"id":"po-1","role":"productOrder","@referredType":"ProductOrder"},{"id":"so-1","role":"serviceOrder","@referredType":"ServiceOrder"}]}}`,
		string(rows[0].Payload))

	*clock = now.Add(48 * time.Hour)
	n, err = f.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Len(t, f.breachEvents(t), 1, "breached exactly once")
}

func TestAResolvedOrClosedOrCancelledTicketNeverBreaches(t *testing.T) {
	f, clock := slaFlow(t)
	ctx := context.Background()
	resolved, _, err := f.uc.OpenTicket(ctx, failedOrder())
	require.NoError(t, err)
	_, err = f.uc.Transition(ctx, domain.TransitionRequest{ID: resolved.ID, To: domain.StatusResolved, Resolution: "fixed"})
	require.NoError(t, err)
	closed, _, err := f.uc.OpenTicket(ctx, domain.TicketRequest{Name: "c", Severity: domain.SeverityMajor, TicketType: "x", Source: domain.SourceManual})
	require.NoError(t, err)
	for _, to := range []string{domain.StatusResolved, domain.StatusClosed} {
		_, err = f.uc.Transition(ctx, domain.TransitionRequest{ID: closed.ID, To: to, Resolution: "fixed"})
		require.NoError(t, err)
	}
	cancelled, _, err := f.uc.OpenTicket(ctx, domain.TicketRequest{Name: "x", Severity: domain.SeverityMajor, TicketType: "x", Source: domain.SourceManual})
	require.NoError(t, err)
	_, err = f.uc.Transition(ctx, domain.TransitionRequest{ID: cancelled.ID, To: domain.StatusCancelled})
	require.NoError(t, err)

	*clock = now.Add(48 * time.Hour)
	n, err := f.uc.BreachOverdue(ctx)

	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, f.breachEvents(t))
}

func TestATicketOpenedBeforeTheClockExistedNeverBreaches(t *testing.T) {
	f, clock := slaFlow(t)
	tk, _, err := f.uc.OpenTicket(context.Background(), failedOrder())
	require.NoError(t, err)
	require.NoError(t, f.db.Exec("UPDATE trouble_tickets SET expected_resolution_date = NULL WHERE id = ?", tk.ID).Error)

	*clock = now.Add(48 * time.Hour)
	n, err := f.uc.BreachOverdue(context.Background())

	require.NoError(t, err)
	assert.Zero(t, n)
}

// breachWithin runs BreachOverdue and returns an error (instead of hanging the test) when it does
// not return within the bound, which is what waiting for a row lock looks like. The call finishes
// once whoever holds the lock lets go, so the caller releases before the test ends.
func breachWithin(t *testing.T, f flow, ctx context.Context, bound time.Duration) (int, error) {
	t.Helper()
	type result struct {
		n   int
		err error
	}
	out := make(chan result, 1)
	go func() {
		n, err := f.uc.BreachOverdue(ctx)
		out <- result{n, err}
	}()
	select {
	case r := <-out:
		return r.n, r.err
	case <-time.After(bound):
		return 0, errors.New("BreachOverdue is still waiting for the held row")
	}
}

// A resolution in flight holds the row while the monitor ticks: the monitor has already listed the
// ticket as overdue (the resolution is not committed), skips the held row, and once the resolution
// commits the ticket is resolved and never breached, now or on later ticks.
func TestAResolutionInFlightWinsOverTheBreach(t *testing.T) {
	db := newDB(t)
	clock := now
	gate := gatedPublisher{OutboxPublisher: publisher.NewOutboxPublisher(), entered: make(chan struct{}, 1), release: make(chan struct{})}
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), gate,
		usecase.WithClock(func() time.Time { return clock }), usecase.WithSLARules(domain.SLARules{"major/*": time.Hour}))
	f := flow{db: db, uc: uc}
	ctx := context.Background()
	tk, _, err := uc.OpenTicket(ctx, failedOrder())
	require.NoError(t, err)
	clock = now.Add(2 * time.Hour)

	resolved := make(chan error, 1)
	go func() {
		_, err := uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "fixed"})
		resolved <- err
	}()
	select {
	case <-gate.entered: // the status is saved and the row locked, the commit is withheld
	case <-time.After(30 * time.Second):
		t.Fatal("the resolution never reached its event")
	}

	n, err := breachWithin(t, f, ctx, 20*time.Second)
	close(gate.release)
	require.NoError(t, <-resolved)
	require.NoError(t, err, "the monitor must skip the row the resolution holds, not wait for it")
	assert.Zero(t, n)

	got, err := uc.GetTicket(ctx, tk.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StatusResolved, got.Status)
	assert.Nil(t, got.SLABreachedAt, "a ticket resolved before its breach commit never breaches")
	assert.Empty(t, f.breachEvents(t))
	n, err = uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, f.breachEvents(t))
}

// raceRepo resolves the ticket between the monitor's list and its lock: the window the re-check
// under the lock covers.
type raceRepo struct {
	ports.Repository
	between func()
}

func (r raceRepo) ListOverdue(ctx context.Context, now time.Time, limit int) ([]string, error) {
	ids, err := r.Repository.ListOverdue(ctx, now, limit)
	if err == nil {
		r.between()
	}
	return ids, err
}

func TestATicketResolvedBetweenTheListAndTheLockIsNotBreached(t *testing.T) {
	f, clock := slaFlow(t)
	ctx := context.Background()
	tk, _, err := f.uc.OpenTicket(ctx, failedOrder())
	require.NoError(t, err)
	*clock = now.Add(2 * time.Hour)
	db := f.db
	repo := raceRepo{Repository: repository.NewRepo(db), between: func() {
		_, err := f.uc.Transition(ctx, domain.TransitionRequest{ID: tk.ID, To: domain.StatusResolved, Resolution: "fixed"})
		require.NoError(t, err)
	}}
	uc := usecase.New(repo, repository.NewTransactionManager(db), publisher.NewOutboxPublisher(),
		usecase.WithClock(func() time.Time { return *clock }), usecase.WithSLARules(domain.SLARules{"major/*": time.Hour}))

	n, err := uc.BreachOverdue(ctx)

	require.NoError(t, err)
	assert.Zero(t, n, "listed as overdue, resolved before the lock: the re-check drops it")
	assert.Empty(t, f.breachEvents(t))
}

func TestBreachSkipsATicketAStatusChangeHolds(t *testing.T) {
	f, clock := slaFlow(t)
	ctx := context.Background()
	tk, _, err := f.uc.OpenTicket(ctx, failedOrder())
	require.NoError(t, err)
	*clock = now.Add(2 * time.Hour)

	// A transaction that holds the row (a resolution in flight): the monitor does not wait for it.
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	tm, repo := repository.NewTransactionManager(f.db), repository.NewRepo(f.db)
	go func() {
		done <- tm.Run(ctx, func(ctx context.Context) error {
			if _, err := repo.FindTicket(ctx, tk.ID, true); err != nil {
				return err
			}
			close(held)
			<-release
			return nil
		})
	}()
	<-held
	n, err := breachWithin(t, f, ctx, 20*time.Second)
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, err, "the monitor must skip the held row, not wait for it")
	assert.Zero(t, n, "the held row is skipped")
	assert.Empty(t, f.breachEvents(t))

	n, err = f.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n, "the next tick takes it")
}

// Several replicas ticking at once breach a ticket once: one event, however they interleave.
func TestReplicasTickingTogetherPublishOneBreachEvent(t *testing.T) {
	f, clock := slaFlow(t)
	for i := 0; i < 5; i++ {
		_, _, err := f.uc.OpenTicket(context.Background(), domain.TicketRequest{Name: "t", Severity: domain.SeverityMajor, TicketType: "x", Source: domain.SourceManual})
		require.NoError(t, err)
	}
	*clock = now.Add(2 * time.Hour)

	var wg sync.WaitGroup
	var mu sync.Mutex
	total := 0
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := f.uc.BreachOverdue(context.Background())
			assert.NoError(t, err)
			mu.Lock()
			total += n
			mu.Unlock()
		}()
	}
	wg.Wait()

	assert.Equal(t, 5, total)
	assert.Len(t, f.breachEvents(t), 5, "one event per ticket")
}

func TestAnEventThatCannotBeWrittenLeavesTheTicketUnmarked(t *testing.T) {
	f, clock := slaFlow(t)
	tk, _, err := f.uc.OpenTicket(context.Background(), failedOrder())
	require.NoError(t, err)
	*clock = now.Add(2 * time.Hour)
	require.NoError(t, f.db.Exec("ALTER TABLE outbox_events ADD CONSTRAINT never CHECK (routing_key <> 'evt.troubleticket.sla.breached') NOT VALID").Error)

	_, err = f.uc.BreachOverdue(context.Background())

	require.Error(t, err)
	got, err := f.uc.GetTicket(context.Background(), tk.ID)
	require.NoError(t, err)
	assert.Nil(t, got.SLABreachedAt, "no breach without its event")
}
