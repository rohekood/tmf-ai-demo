package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/adapter/inventory/standin"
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
	repo := repository.NewRepo(db)
	uc := usecase.New(repo, repository.NewTransactionManager(db), publisher.NewOutboxPublisher(), standin.New(repo),
		usecase.WithPoolAdmin(standin.New(repo)), usecase.WithClock(func() time.Time { return now }))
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
		{"id":"i1","action":"add","state":"cancelled","cancellationReason":"moved","cancellationDate":"2026-12-28T09:00:00Z","resource":{"id":"`+o.Items[0].Resource.ID+`","name":"OLT-01/1/1","resourceSpecification":{"id":"RS_PORT"}}},
		{"id":"i2","action":"add","state":"cancelled","cancellationReason":"moved","cancellationDate":"2026-12-28T09:00:00Z","resource":{"id":"`+o.Items[1].Resource.ID+`","name":"100","resourceSpecification":{"id":"RS_VLAN"}}}]}}`, string(rows[1].Payload))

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

func deleteItems(ids ...string) []domain.ItemRelease {
	var out []domain.ItemRelease
	for _, id := range ids {
		out = append(out, domain.ItemRelease{ID: id, Action: domain.ActionDelete})
	}
	return out
}

// The delete action: one item is released, exactly its resource is freed, and the cancelled
// event carries that item alone while the order is still completed.
func TestDeleteAction_ReleasesOneItemAndRecordsAnEventOfThatItemAlone(t *testing.T) {
	f := newFlow(t)
	o, _, err := f.uc.CreateOrder(userCtx(), request("rfs-1", "RS_PORT", "RS_VLAN", "RS_ONT"))
	require.NoError(t, err)

	got, err := f.uc.CancelOrder(userCtx(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("i2"), Reason: "vlan changed"})

	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State)
	assert.Equal(t, 1, f.allocated(t, "RS_PORT"))
	assert.Zero(t, f.allocated(t, "RS_VLAN"), "the VLAN is free")
	assert.Equal(t, 1, f.allocated(t, "RS_ONT"))
	rows := f.outbox(t)
	require.Len(t, rows, 2)
	assert.Equal(t, domain.EvtResourceOrderCancelled, rows[1].RoutingKey)
	assert.JSONEq(t, `{"resourceOrder":{"id":"`+o.ID+`","externalId":"rfs-1","state":"completed","cancellationReason":"vlan changed",
		"cancellationDate":"2026-12-28T09:00:00Z","completionDate":"2026-12-28T09:00:00Z","orderItem":[
		{"id":"i2","action":"add","state":"cancelled","cancellationReason":"vlan changed","cancellationDate":"2026-12-28T09:00:00Z","resource":{"id":"`+o.Items[1].Resource.ID+`","name":"100","resourceSpecification":{"id":"RS_VLAN"}}}]}}`, string(rows[1].Payload))

	// A repeat changes nothing: no second event, nothing freed twice.
	_, err = f.uc.CancelOrder(userCtx(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("i2")})
	require.NoError(t, err)
	assert.Len(t, f.outbox(t), 2)

	// The freed resource goes to another order; the late repeat must not free it from there.
	other, _, err := f.uc.CreateOrder(userCtx(), request("rfs-2", "RS_VLAN"))
	require.NoError(t, err)
	assert.Equal(t, o.Items[1].Resource.ID, other.Items[0].Resource.ID, "the released VLAN is the next one out")
	_, err = f.uc.CancelOrder(userCtx(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("i2")})
	require.NoError(t, err)
	_, err = f.uc.CancelOrder(userCtx(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Reason: "all"})
	require.NoError(t, err)
	assert.Equal(t, 1, f.allocated(t, "RS_VLAN"), "the other order keeps the VLAN")
	assert.Zero(t, f.allocated(t, "RS_PORT"))
	assert.Zero(t, f.allocated(t, "RS_ONT"))
	last := f.outbox(t)[3] // the whole-order cancellation after the allocation of rfs-2
	assert.Equal(t, domain.EvtResourceOrderCancelled, last.RoutingKey)
	var ev struct {
		ResourceOrder struct {
			State     string
			OrderItem []struct{ ID string } `json:"orderItem"`
		} `json:"resourceOrder"`
	}
	require.NoError(t, json.Unmarshal(last.Payload, &ev))
	assert.Equal(t, domain.StateCancelled, ev.ResourceOrder.State)
	require.Len(t, ev.ResourceOrder.OrderItem, 2, "the item released earlier is not announced again")
	assert.Equal(t, []string{"i1", "i3"}, []string{ev.ResourceOrder.OrderItem[0].ID, ev.ResourceOrder.OrderItem[1].ID})
}

// A cancellation of the order and the deletion of one of its items race, many times: each resource
// is freed once and every released item is announced exactly once, whoever wins (a whole-order
// cancellation lists the several items it releases in one event; the deletion lists its own item).
func TestDeleteAction_RacingTheCancellationOfTheOrderNeverFreesAResourceTwice(t *testing.T) {
	for round := 0; round < 5; round++ {
		f := newFlow(t)
		o, _, err := f.uc.CreateOrder(userCtx(), request("rfs-1", "RS_PORT", "RS_VLAN"))
		require.NoError(t, err)

		requests := []domain.CancelRequest{
			{Order: domain.OrderRef{ID: o.ID}},
			{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("i1")},
			{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("i1")},
			{Order: domain.OrderRef{ExternalID: "rfs-1"}},
		}
		errs := make(chan error, len(requests))
		start := make(chan struct{})
		for _, r := range requests {
			go func() {
				<-start
				_, err := f.uc.CancelOrder(userCtx(), r)
				errs <- err
			}()
		}
		close(start)
		for range requests {
			select {
			case err := <-errs:
				require.NoError(t, err)
			case <-time.After(30 * time.Second):
				t.Fatal("a release did not end in 30s")
			}
		}

		assert.Zero(t, f.allocated(t, "RS_PORT"))
		assert.Zero(t, f.allocated(t, "RS_VLAN"))
		released := map[string]int{}
		for _, row := range f.outbox(t)[1:] {
			require.Equal(t, domain.EvtResourceOrderCancelled, row.RoutingKey)
			var ev struct {
				ResourceOrder struct {
					OrderItem []struct{ ID string } `json:"orderItem"`
				} `json:"resourceOrder"`
			}
			require.NoError(t, json.Unmarshal(row.Payload, &ev))
			for _, it := range ev.ResourceOrder.OrderItem {
				released[it.ID]++
			}
		}
		assert.Equal(t, map[string]int{"i1": 1, "i2": 1}, released, "every item is announced as released exactly once")
		got, err := f.uc.GetOrder(context.Background(), o.ID)
		require.NoError(t, err)
		assert.Equal(t, domain.StateCancelled, got.State)
	}
}

// Deleting different items of one order at once releases both and cancels the order once.
func TestDeleteAction_DeletingTheItemsOfAnOrderAtOnceCancelsItOnce(t *testing.T) {
	f := newFlow(t)
	o, _, err := f.uc.CreateOrder(userCtx(), request("rfs-1", "RS_PORT", "RS_VLAN"))
	require.NoError(t, err)
	errs := make(chan error, 2)
	start := make(chan struct{})
	for _, id := range []string{"i1", "i2"} {
		go func() {
			<-start
			_, err := f.uc.CancelOrder(userCtx(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems(id)})
			errs <- err
		}()
	}
	close(start)
	for i := 0; i < 2; i++ {
		select {
		case err := <-errs:
			require.NoError(t, err)
		case <-time.After(30 * time.Second):
			t.Fatal("a deletion did not end in 30s")
		}
	}

	got, err := f.uc.GetOrder(context.Background(), o.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCancelled, got.State, "the last release cancels the order")
	assert.Zero(t, f.allocated(t, "RS_PORT"))
	assert.Zero(t, f.allocated(t, "RS_VLAN"))
	assert.Len(t, f.outbox(t), 3, "completed, and one cancelled event per item")
}

func TestDeleteAction_AnUnknownItemReleasesNothing(t *testing.T) {
	f := newFlow(t)
	o, _, err := f.uc.CreateOrder(userCtx(), request("rfs-1", "RS_PORT", "RS_VLAN"))
	require.NoError(t, err)

	_, err = f.uc.CancelOrder(userCtx(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("i1", "nope")})

	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.Equal(t, 1, f.allocated(t, "RS_PORT"))
	assert.Len(t, f.outbox(t), 1)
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

// fillPools completes n two-item (port, VLAN) orders, leaving 8-n of each free.
func (f flow) fillPools(t *testing.T, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		o, _, err := f.uc.CreateOrder(userCtx(), request(fmt.Sprint("fill-", i), "RS_PORT", "RS_VLAN"))
		require.NoError(t, err)
		require.Equal(t, domain.StateCompleted, o.State)
	}
}

// racer is a transaction that takes the last port and VLAN for an order of its own and holds
// them until end is closed, then commits or rolls back.
type racer struct {
	holding chan struct{}
	end     chan struct{}
	done    chan error
}

var errRacerRollsBack = errors.New("the racer rolls back")

func (f flow) startRacer(t *testing.T, commit bool) racer {
	t.Helper()
	r := racer{holding: make(chan struct{}), end: make(chan struct{}), done: make(chan error, 1)}
	repo := repository.NewRepo(f.db)
	o := domain.NewOrder(request("racer", "RS_PORT", "RS_VLAN"), now)
	go func() {
		r.done <- repository.NewTransactionManager(f.db).Run(context.Background(), func(ctx context.Context) error {
			if _, _, err := repo.CreateOrder(ctx, o); err != nil {
				return err
			}
			for _, it := range o.Items {
				if _, err := repo.Allocate(ctx, it.UID, it.SpecificationID, now); err != nil {
					return err
				}
			}
			close(r.holding)
			<-r.end
			if commit {
				return nil
			}
			return errRacerRollsBack
		})
	}()
	<-r.holding
	return r
}

type outcome struct {
	order domain.Order
	err   error
}

// asyncCreate runs CreateOrder in the background.
func (f flow) asyncCreate(external string, specs ...string) <-chan outcome {
	c := make(chan outcome, 1)
	go func() {
		o, _, err := f.uc.CreateOrder(userCtx(), request(external, specs...))
		c <- outcome{o, err}
	}()
	return c
}

// A request that finds the last port and VLAN locked by a transaction that rolls back is not told
// the pools are empty: it waits for the racer and completes with the freed resources.
func TestExhaustionRace_ARacerThatRollsBackLeavesTheOrderCompleted(t *testing.T) {
	f := newFlow(t)
	f.fillPools(t, 7)
	r := f.startRacer(t, false)

	second := f.asyncCreate("second", "RS_PORT", "RS_VLAN")
	select {
	case got := <-second:
		t.Fatalf("the request must wait for the racer, got %+v", got)
	case <-time.After(500 * time.Millisecond):
	}
	close(r.end)
	require.ErrorIs(t, <-r.done, errRacerRollsBack)

	got := <-second
	require.NoError(t, got.err)
	assert.Equal(t, domain.StateCompleted, got.order.State)
	assert.Equal(t, "OLT-01/1/8", got.order.Items[0].Resource.Value)
	assert.Equal(t, 8, f.allocated(t, "RS_PORT"))
	assert.Equal(t, 8, f.allocated(t, "RS_VLAN"))
	for _, row := range f.outbox(t) {
		assert.NotEqual(t, "evt.resource.order.failed", row.RoutingKey, "no failed order was ever stored")
	}
}

// When the racer commits the pools really are empty: the waiting request fails, once.
func TestExhaustionRace_ARacerThatCommitsLeavesTheOrderFailed(t *testing.T) {
	f := newFlow(t)
	f.fillPools(t, 7)
	r := f.startRacer(t, true)

	second := f.asyncCreate("second", "RS_PORT", "RS_VLAN")
	time.Sleep(200 * time.Millisecond)
	close(r.end)
	require.NoError(t, <-r.done)

	got := <-second
	require.NoError(t, got.err)
	assert.Equal(t, domain.StateFailed, got.order.State)
	assert.Equal(t, "no free resource of RS_PORT in the pool", got.order.Reason)
	assert.Equal(t, 8, f.allocated(t, "RS_PORT"))
	assert.Equal(t, 8, f.allocated(t, "RS_VLAN"))
}

// A pool that is empty with nothing in flight fails at once, without waiting on anyone.
func TestExhaustionRace_ATrulyExhaustedPoolFailsFast(t *testing.T) {
	f := newFlow(t)
	f.fillPools(t, 8)

	start := time.Now()
	o, _, err := f.uc.CreateOrder(userCtx(), request("late", "RS_PORT", "RS_VLAN"))

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, o.State)
	assert.Less(t, time.Since(start), 2*time.Second)
}

// A pool that is empty while another pool's last resource is locked does not wait on that pool.
func TestExhaustionRace_AnEmptyPoolDoesNotWaitOnAnotherPoolsContender(t *testing.T) {
	f := newFlow(t)
	f.fillPools(t, 8) // ports and VLANs empty; ONTs untouched
	holder := make(chan struct{})
	held := make(chan struct{})
	done := make(chan error, 1)
	repo := repository.NewRepo(f.db)
	o := domain.NewOrder(request("ont-holder", "RS_ONT"), now)
	go func() {
		done <- repository.NewTransactionManager(f.db).Run(context.Background(), func(ctx context.Context) error {
			if _, _, err := repo.CreateOrder(ctx, o); err != nil {
				return err
			}
			if _, err := repo.Allocate(ctx, o.Items[0].UID, "RS_ONT", now); err != nil {
				return err
			}
			close(held)
			<-holder
			return nil
		})
	}()
	<-held
	start := time.Now()
	got, _, err := f.uc.CreateOrder(userCtx(), request("port-only", "RS_PORT"))
	close(holder)
	require.NoError(t, <-done)
	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Less(t, time.Since(start), 2*time.Second)
}

// Many requests race a multi-item racer that rolls back: none ends failed while capacity remains.
func TestExhaustionRace_ManyRequestsAroundARollingBackRacer(t *testing.T) {
	f := newFlow(t)
	f.fillPools(t, 5) // three of each left
	r := f.startRacer(t, false)
	const racers = 6 // three orders fit once the racer lets go; three fail honestly
	var results []<-chan outcome
	for i := 0; i < racers; i++ {
		results = append(results, f.asyncCreate(fmt.Sprint("many-", i), "RS_PORT", "RS_VLAN"))
	}
	time.Sleep(300 * time.Millisecond)
	close(r.end)
	require.ErrorIs(t, <-r.done, errRacerRollsBack)

	completed := 0
	for _, c := range results {
		got := <-c
		require.NoError(t, got.err)
		if got.order.State == domain.StateCompleted {
			completed++
		}
	}
	assert.Equal(t, 3, completed, "all three free resources of each pool went to the requests once the racer let go")
	assert.Equal(t, 8, f.allocated(t, "RS_PORT"))
}

// Pool administration through the use cases: a port is added, one is retired (by alice, recorded
// in the audit trail), and orders take every resource but the retired one before the pool is
// exhausted.
func TestPoolAdministration_ARetiredResourceIsNeverHandedOutAndTheChangeIsAudited(t *testing.T) {
	f := newFlow(t)
	ctx := userCtx()

	added, err := f.uc.AddPoolResource(ctx, "RS_PORT", "OLT-02/1/1")
	require.NoError(t, err)
	resources, _, err := f.uc.ListPoolResources(ctx, "RS_PORT", domain.PoolResourceFilter{State: domain.ResourceFree, Limit: 100})
	require.NoError(t, err)
	require.Len(t, resources, 9)
	retired, err := f.uc.RetirePoolResource(ctx, "RS_PORT", resources[3].ID)
	require.NoError(t, err)
	require.Equal(t, "OLT-01/1/4", retired.Value)

	var handed []string
	for i := 0; i < 8; i++ {
		o, _, err := f.uc.CreateOrder(ctx, request(fmt.Sprint("rfs-", i), "RS_PORT"))
		require.NoError(t, err)
		require.Equal(t, domain.StateCompleted, o.State, "order %d", i)
		handed = append(handed, o.Items[0].Resource.Value)
	}
	assert.NotContains(t, handed, "OLT-01/1/4")
	assert.Contains(t, handed, added.Value, "the added one is handed out")

	o, _, err := f.uc.CreateOrder(ctx, request("rfs-9", "RS_PORT"))
	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, o.State, "nine were added or seeded, one retired: eight")
	pool, err := f.uc.GetPool(ctx, "RS_PORT")
	require.NoError(t, err)
	assert.Equal(t, 8, pool.Total)
	assert.Equal(t, 1, pool.Retired)

	var user string
	require.NoError(t, f.db.Raw(`SELECT user_name FROM audit.logged_actions
		WHERE table_name = 'pool_items' AND action = 'U' AND new_data->>'retired_at' IS NOT NULL
		AND (new_data->>'id') = ?`, retired.ID).Scan(&user).Error)
	assert.Equal(t, "alice", user, "who retired the resource is recorded")
}
