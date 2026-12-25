package publisher_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/adapter/publisher"
	"tmf/services/resource-allocation/internal/adapter/repository"
	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/usecase"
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

func (f flow) allocated(t *testing.T, spec string) int {
	t.Helper()
	var n int64
	require.NoError(t, f.db.Table("pool_items").Where("resource_specification_id = ? AND allocated_item_id IS NOT NULL", spec).Count(&n).Error)
	return int(n)
}

// userCtx is a request context as the HTTP middleware builds it.
func userCtx() context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "alice")
	return context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")
}

func request(external string, specs ...string) domain.OrderRequest {
	r := domain.OrderRequest{ExternalID: external}
	for i, s := range specs {
		r.Items = append(r.Items, domain.ItemRequest{ID: fmt.Sprint("i", i+1), SpecificationID: s})
	}
	return r
}

func TestCreateAndCancel_EachWritesItsOutboxRowWithTheUserAndCorrelation(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()

	o, created, err := f.uc.CreateOrder(ctx, request("rfs-1", "RS_PORT", "RS_VLAN"))
	require.NoError(t, err)
	require.True(t, created)
	rows := f.outbox(t)
	require.Len(t, rows, 1)
	assert.Equal(t, domain.EvtResourceOrderCompleted, rows[0].RoutingKey)
	assert.Equal(t, repository.StatusPending, rows[0].Status)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[0].Headers))
	assert.JSONEq(t, `{"resourceOrder":{"id":"`+o.ID+`","externalId":"rfs-1","state":"completed","completionDate":"2026-12-28T09:00:00Z","orderItem":[
		{"id":"i1","action":"add","state":"completed","resource":{"id":"`+o.Items[0].Resource.ID+`","name":"OLT-01/1/1","resourceSpecification":{"id":"RS_PORT"}}},
		{"id":"i2","action":"add","state":"completed","resource":{"id":"`+o.Items[1].Resource.ID+`","name":"100","resourceSpecification":{"id":"RS_VLAN"}}}]}}`, string(rows[0].Payload))

	_, created, err = f.uc.CreateOrder(ctx, request("rfs-1", "RS_PORT", "RS_VLAN"))
	require.NoError(t, err)
	assert.False(t, created)
	require.Len(t, f.outbox(t), 1, "a repeated command records no event")

	_, err = f.uc.CancelOrder(ctx, domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Reason: "moved"})
	require.NoError(t, err)
	rows = f.outbox(t)
	require.Len(t, rows, 2)
	assert.Equal(t, domain.EvtResourceOrderCancelled, rows[1].RoutingKey)
	assert.JSONEq(t, `{"resourceOrder":{"id":"`+o.ID+`","externalId":"rfs-1","state":"cancelled","cancellationReason":"moved",
		"cancellationDate":"2026-12-28T09:00:00Z","completionDate":"2026-12-28T09:00:00Z","orderItem":[
		{"id":"i1","action":"add","state":"cancelled","resource":{"id":"`+o.Items[0].Resource.ID+`","name":"OLT-01/1/1","resourceSpecification":{"id":"RS_PORT"}}},
		{"id":"i2","action":"add","state":"cancelled","resource":{"id":"`+o.Items[1].Resource.ID+`","name":"100","resourceSpecification":{"id":"RS_VLAN"}}}]}}`, string(rows[1].Payload))

	_, err = f.uc.CancelOrder(ctx, domain.CancelRequest{Order: domain.OrderRef{ExternalID: "rfs-1"}})
	require.NoError(t, err)
	assert.Len(t, f.outbox(t), 2, "cancelling twice records one event")
	assert.Zero(t, f.allocated(t, "RS_PORT"))
	assert.Zero(t, f.allocated(t, "RS_VLAN"))
}

func TestFailedOrder_RecordsTheFailedEventAndHoldsNothing(t *testing.T) {
	f := newFlow(t)
	for i := 0; i < 8; i++ {
		_, _, err := f.uc.CreateOrder(userCtx(), request(fmt.Sprint("fill-", i), "RS_VLAN"))
		require.NoError(t, err)
	}

	o, created, err := f.uc.CreateOrder(userCtx(), request("rfs-9", "RS_PORT", "RS_VLAN"))

	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, domain.StateFailed, o.State)
	rows := f.outbox(t)
	require.Len(t, rows, 9)
	assert.Equal(t, domain.EvtResourceOrderFailed, rows[8].RoutingKey)
	assert.JSONEq(t, `{"resourceOrder":{"id":"`+o.ID+`","externalId":"rfs-9","state":"failed","reason":"no free resource of RS_VLAN in the pool","orderItem":[
		{"id":"i1","action":"add","state":"failed","resource":{"resourceSpecification":{"id":"RS_PORT"}}},
		{"id":"i2","action":"add","state":"failed","reason":"no free resource of RS_VLAN in the pool","resource":{"resourceSpecification":{"id":"RS_VLAN"}}}]}}`, string(rows[8].Payload))
	assert.Zero(t, f.allocated(t, "RS_PORT"), "the port taken before the VLAN was refused rolled back")

	again, created, err := f.uc.CreateOrder(userCtx(), request("rfs-9", "RS_PORT", "RS_VLAN"))
	require.NoError(t, err)
	assert.False(t, created, "a repeated command of a failed order does not retry it")
	assert.Equal(t, o.ID, again.ID)
	assert.Len(t, f.outbox(t), 9)
}

func TestEvents_StoreNoHeadersForAContextWithoutIdentity(t *testing.T) {
	f := newFlow(t)
	_, _, err := f.uc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
	require.NoError(t, err)
	rows := f.outbox(t)
	require.Len(t, rows, 1)
	assert.JSONEq(t, `{}`, string(rows[0].Headers))
}

// The state change and its event commit or roll back together.
func TestStateAndEvent_RollBackTogether(t *testing.T) {
	f := newFlow(t)
	tm := repository.NewTransactionManager(f.db)
	repo := repository.NewRepo(f.db)
	pub := publisher.NewOutboxPublisher()
	boom := errors.New("boom")
	o := domain.NewOrder(request("rfs-1", "RS_PORT"), now)

	err := tm.Run(context.Background(), func(ctx context.Context) error {
		if _, _, err := repo.CreateOrder(ctx, o); err != nil {
			return err
		}
		if _, err := repo.Allocate(ctx, o.Items[0].UID, "RS_PORT", now); err != nil {
			return err
		}
		if err := pub.PublishOrderCompleted(ctx, o); err != nil {
			return err
		}
		return boom
	})
	require.ErrorIs(t, err, boom)
	assert.Empty(t, f.outbox(t), "the event rolled back with the order")
	var n int64
	require.NoError(t, f.db.Table("resource_orders").Count(&n).Error)
	assert.Zero(t, n)
	assert.Zero(t, f.allocated(t, "RS_PORT"), "and the allocation with both")

	// The other way round: the event cannot be written, so the allocation is rolled back too.
	require.NoError(t, f.db.Exec("ALTER TABLE outbox_events RENAME COLUMN payload TO payload_gone").Error)
	_, _, err = f.uc.CreateOrder(context.Background(), request("rfs-2", "RS_PORT"))
	require.Error(t, err)
	require.NoError(t, f.db.Table("resource_orders").Count(&n).Error)
	assert.Zero(t, n)
	assert.Zero(t, f.allocated(t, "RS_PORT"))
}

func TestPublish_OutsideATransactionIsRefused(t *testing.T) {
	pub := publisher.NewOutboxPublisher()
	ctx := context.Background()

	assert.ErrorIs(t, pub.PublishOrderCompleted(ctx, domain.Order{}), repository.ErrNoTransaction)
	assert.ErrorIs(t, pub.PublishOrderFailed(ctx, domain.Order{}), repository.ErrNoTransaction)
	assert.ErrorIs(t, pub.PublishOrderCancelled(ctx, domain.Order{}), repository.ErrNoTransaction)
}

func TestOutboxEvents_IsNotAudited(t *testing.T) {
	f := newFlow(t)
	_, _, err := f.uc.CreateOrder(userCtx(), request("rfs-1", "RS_PORT"))
	require.NoError(t, err)

	var triggers, audited int64
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM information_schema.triggers WHERE event_object_table = 'outbox_events'`).Scan(&triggers).Error)
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'outbox_events'`).Scan(&audited).Error)
	assert.Zero(t, triggers)
	assert.Zero(t, audited)
	require.NoError(t, f.db.Raw(`SELECT count(*) FROM audit.logged_actions WHERE table_name = 'pool_items' AND user_name = 'alice'`).Scan(&audited).Error)
	assert.EqualValues(t, 1, audited, "the allocation is audited under the acting user")
}

// Concurrent orders for a pool of eight ONTs through the whole stack: exactly eight complete, each
// with a resource of its own, the others fail without holding anything, and every order and its
// event is recorded.
func TestConcurrentOrders_NeverAllocateAResourceTwice(t *testing.T) {
	f := newFlow(t)
	const racers = 24
	results := make(chan domain.Order, racers)
	errs := make(chan error, racers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			o, created, err := f.uc.CreateOrder(userCtx(), request(fmt.Sprint("race-", i), "RS_ONT"))
			if err == nil && !created {
				err = errors.New("a new external id must create an order")
			}
			results <- o
			errs <- err
		}()
	}
	close(start)
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	held := map[string]int{}
	completed, failed := 0, 0
	for o := range results {
		switch o.State {
		case domain.StateCompleted:
			completed++
			held[o.Items[0].Resource.Value]++
		case domain.StateFailed:
			failed++
			assert.Nil(t, o.Items[0].Resource)
		default:
			t.Errorf("unexpected state %q", o.State)
		}
	}
	assert.Equal(t, 8, completed)
	assert.Equal(t, racers-8, failed)
	assert.Len(t, held, 8, "eight distinct resources")
	for v, n := range held {
		assert.Equal(t, 1, n, "%s was handed to %d orders", v, n)
	}
	assert.Equal(t, 8, f.allocated(t, "RS_ONT"))
	assert.Len(t, f.outbox(t), racers, "one event per order")

	var live int64
	require.NoError(t, f.db.Table("resource_order_items").Where("state = 'completed'").Count(&live).Error)
	assert.EqualValues(t, 8, live)
	var distinct int64
	require.NoError(t, f.db.Table("resource_order_items").Where("state = 'completed'").Distinct("pool_item_id").Count(&distinct).Error)
	assert.EqualValues(t, 8, distinct)
}

// Multi-item orders race for two pools: the winners hold one port and one VLAN each, nothing leaks
// from the losers (their partial allocation rolls back).
func TestConcurrentMultiItemOrders_HoldNothingWhenTheyFail(t *testing.T) {
	f := newFlow(t)
	const racers = 16
	var wg sync.WaitGroup
	var mu sync.Mutex
	completed := 0
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			o, _, err := f.uc.CreateOrder(userCtx(), request(fmt.Sprint("multi-", i), "RS_PORT", "RS_VLAN"))
			assert.NoError(t, err)
			if o.State == domain.StateCompleted {
				mu.Lock()
				completed++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	assert.Equal(t, 8, completed)
	assert.Equal(t, 8, f.allocated(t, "RS_PORT"))
	assert.Equal(t, 8, f.allocated(t, "RS_VLAN"))
}

// The same external id sent many times at once: one order, one allocation, one event.
func TestConcurrentDuplicates_AllocateOnce(t *testing.T) {
	f := newFlow(t)
	const racers = 8
	ids := make(chan string, racers)
	createdCount := make(chan bool, racers)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			o, created, err := f.uc.CreateOrder(userCtx(), request("same", "RS_PORT", "RS_ONT"))
			assert.NoError(t, err)
			ids <- o.ID
			createdCount <- created
		}()
	}
	close(start)
	wg.Wait()
	close(ids)
	close(createdCount)

	first := ""
	for id := range ids {
		if first == "" {
			first = id
		}
		assert.Equal(t, first, id, "every caller sees the one order")
	}
	creators := 0
	for c := range createdCount {
		if c {
			creators++
		}
	}
	assert.Equal(t, 1, creators)
	assert.Equal(t, 1, f.allocated(t, "RS_PORT"))
	assert.Equal(t, 1, f.allocated(t, "RS_ONT"))
	assert.Len(t, f.outbox(t), 1)
}

// Two cancellations of one order at once: it is released once and one event is recorded.
func TestConcurrentCancellations_ReleaseOnce(t *testing.T) {
	f := newFlow(t)
	o, _, err := f.uc.CreateOrder(userCtx(), request("rfs-1", "RS_PORT"))
	require.NoError(t, err)

	errs := make(chan error, 4)
	start := make(chan struct{})
	for i := 0; i < 4; i++ {
		go func() {
			<-start
			_, err := f.uc.CancelOrder(userCtx(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}})
			errs <- err
		}()
	}
	close(start)
	for i := 0; i < 4; i++ {
		require.NoError(t, <-errs)
	}
	var n int64
	require.NoError(t, f.db.Model(&repository.OutboxEventModel{}).Where("routing_key = ?", domain.EvtResourceOrderCancelled).Count(&n).Error)
	assert.EqualValues(t, 1, n)
	assert.Zero(t, f.allocated(t, "RS_PORT"))
}

// Allocate, cancel and allocate again repeatedly: the freed resource is always the next one out.
func TestAllocateCancelCycle_ReusesTheFreedResource(t *testing.T) {
	f := newFlow(t)
	for i := 0; i < 3; i++ {
		o, _, err := f.uc.CreateOrder(userCtx(), request(fmt.Sprint("cycle-", i), "RS_VLAN"))
		require.NoError(t, err)
		assert.Equal(t, "100", o.Items[0].Resource.Value)
		_, err = f.uc.CancelOrder(userCtx(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}})
		require.NoError(t, err)
	}
}
