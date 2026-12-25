package publisher_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/assurance/internal/adapter/publisher"
	"tmf/services/assurance/internal/adapter/repository"
	"tmf/services/assurance/internal/core/domain"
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
		"creationDate":"2026-12-28T09:00:00Z","statusChangeDate":"2026-12-28T09:00:00Z",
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
		"creationDate":"2026-12-28T09:00:00Z","statusChangeDate":"2026-12-28T09:00:00Z","resolutionDate":"2026-12-28T09:00:00Z",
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
