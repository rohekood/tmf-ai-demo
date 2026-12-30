package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/assurance/internal/adapter/publisher"
	"tmf/services/assurance/internal/adapter/repository"
	"tmf/services/assurance/internal/core/domain"
	"tmf/services/assurance/internal/usecase"
)

// partyTypes is Customer Management: org-* is an Organization, anything else an Individual.
type partyTypes struct{}

func (partyTypes) PartyType(_ context.Context, id string) (string, error) {
	if len(id) >= 4 && id[:4] == "org-" {
		return "Organization", nil
	}
	return "Individual", nil
}

type orderFlow struct {
	db    *gorm.DB
	uc    *usecase.OrderSLA
	clock *time.Time
}

// orderSLAFlow is the order clock over a real database; a B2B order has an hour.
func orderSLAFlow(t *testing.T) orderFlow {
	t.Helper()
	db := newDB(t)
	clock := now
	uc := usecase.NewOrderSLA(repository.NewOrderSLARepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(), partyTypes{},
		usecase.WithOrderClock(func() time.Time { return clock }), usecase.WithOrderSLARules(domain.OrderSLARules{"*": time.Hour}))
	return orderFlow{db: db, uc: uc, clock: &clock}
}

func (f orderFlow) events(t *testing.T) []repository.OutboxEventModel {
	t.Helper()
	var rows []repository.OutboxEventModel
	require.NoError(t, f.db.Where("routing_key = ?", domain.EvtOrderSLABreached).Order("created_at, id").Find(&rows).Error)
	return rows
}

func (f orderFlow) place(t *testing.T, customer string) string {
	t.Helper()
	id := uuid.NewString()
	_, err := f.uc.StartOrderClock(context.Background(), domain.PlacedOrder{OrderID: id, SagaID: "saga-1", CustomerID: customer})
	require.NoError(t, err)
	return id
}

func TestOrderBreachEventCarriesTheOrderAndItsDueDateAndIsPublishedOnce(t *testing.T) {
	f := orderSLAFlow(t)
	ctx := userCtx()
	id := f.place(t, "org-1")

	n, err := f.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "not due yet")

	*f.clock = now.Add(time.Hour + time.Minute)
	n, err = f.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	rows := f.events(t)
	require.Len(t, rows, 1)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	var got struct {
		OrderSLA map[string]any `json:"orderSla"`
	}
	require.NoError(t, jsonUnmarshal(rows[0].Payload, &got))
	assert.NotEmpty(t, got.OrderSLA["id"])
	delete(got.OrderSLA, "id")
	assert.Equal(t, map[string]any{
		"orderId": id, "sagaId": "saga-1", "customerId": "org-1", "status": "open",
		"placedDate": "2026-12-28T09:00:00Z", "expectedFulfilmentDate": "2026-12-28T10:00:00Z", "slaBreachDate": "2026-12-28T10:01:00Z",
	}, got.OrderSLA)

	*f.clock = now.Add(48 * time.Hour)
	n, err = f.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Len(t, f.events(t), 1, "breached exactly once")
}

func TestAB2COrderHasNoClockAndAFulfilledOrCancelledOneNeverBreaches(t *testing.T) {
	f := orderSLAFlow(t)
	ctx := context.Background()
	f.place(t, "cust-1")
	fulfilled, cancelled := f.place(t, "org-1"), f.place(t, "org-2")
	_, err := f.uc.EndOrderClock(ctx, fulfilled, domain.OrderSLAFulfilled)
	require.NoError(t, err)
	_, err = f.uc.EndOrderClock(ctx, cancelled, domain.OrderSLACancelled)
	require.NoError(t, err)
	var clocks int64
	require.NoError(t, f.db.Table("order_slas").Count(&clocks).Error)
	assert.EqualValues(t, 2, clocks, "the consumer's order has none")

	*f.clock = now.Add(48 * time.Hour)
	n, err := f.uc.BreachOverdue(ctx)

	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Empty(t, f.events(t))
}

// A fulfilment in flight holds the row while the monitor ticks: the monitor skips the held row and,
// once the fulfilment commits, the order is fulfilled and never breaches, now or later.
func TestAFulfilmentInFlightWinsOverTheBreach(t *testing.T) {
	f := orderSLAFlow(t)
	ctx := context.Background()
	id := f.place(t, "org-1")
	*f.clock = now.Add(2 * time.Hour)

	tm, repo := repository.NewTransactionManager(f.db), repository.NewOrderSLARepo(f.db)
	held, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() {
		done <- tm.Run(ctx, func(ctx context.Context) error {
			c, err := repo.LockOrderSLA(ctx, id)
			if err != nil {
				return err
			}
			close(held)
			<-release
			c.Close(domain.OrderSLAFulfilled, *f.clock)
			return repo.SaveOrderSLAClose(ctx, c)
		})
	}()
	<-held
	type result struct {
		n   int
		err error
	}
	out := make(chan result, 1)
	go func() {
		n, err := f.uc.BreachOverdue(ctx)
		out <- result{n, err}
	}()
	var r result
	select {
	case r = <-out:
	case <-time.After(20 * time.Second):
		r.err = errors.New("BreachOverdue is waiting for the held row")
	}
	close(release)
	require.NoError(t, <-done)
	require.NoError(t, r.err, "the monitor must skip the held row, not wait for it")
	assert.Zero(t, r.n)

	n, err := f.uc.BreachOverdue(ctx)
	require.NoError(t, err)
	assert.Zero(t, n, "fulfilled: never breached")
	assert.Empty(t, f.events(t))
}

// Several replicas ticking at once breach each order once: one event per order, however they interleave.
func TestReplicasTickingTogetherPublishOneOrderBreachEventPerOrder(t *testing.T) {
	f := orderSLAFlow(t)
	for i := 0; i < 5; i++ {
		f.place(t, "org-1")
	}
	*f.clock = now.Add(2 * time.Hour)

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
	assert.Len(t, f.events(t), 5)
}

func TestAnOrderEventThatCannotBeWrittenLeavesTheClockUnmarked(t *testing.T) {
	f := orderSLAFlow(t)
	id := f.place(t, "org-1")
	*f.clock = now.Add(2 * time.Hour)
	require.NoError(t, f.db.Exec("ALTER TABLE outbox_events ADD CONSTRAINT never_order CHECK (routing_key <> 'evt.order.sla.breached') NOT VALID").Error)

	_, err := f.uc.BreachOverdue(context.Background())

	require.Error(t, err)
	got, err := repository.NewOrderSLARepo(f.db).FindOrderSLA(context.Background(), id)
	require.NoError(t, err)
	assert.Nil(t, got.BreachedAt, "no breach without its event")
}

func TestPublishOrderSLABreachedNeedsATransaction(t *testing.T) {
	s, err := domain.NewOrderSLA(domain.PlacedOrder{OrderID: uuid.NewString(), CustomerID: "org-1"}, now, domain.DefaultOrderSLARules())
	require.NoError(t, err)
	assert.ErrorIs(t, publisher.NewOutboxPublisher().PublishOrderSLABreached(context.Background(), s), repository.ErrNoTransaction)
}

func jsonUnmarshal(b []byte, v any) error { return json.Unmarshal(b, v) }
