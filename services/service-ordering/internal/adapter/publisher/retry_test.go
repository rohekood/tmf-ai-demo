package publisher_test

import (
	"context"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

const (
	retryTicket = "8f14e45f-ceea-467a-9575-1d1f4b2a2b11"
	otherTicket = "e4da3b7f-bbce-4345-9777-2b0f0e0a1c22"
)

// failed stores the order of the product order and moves it to failed.
func (f flow) failed(t *testing.T, productOrder string) domain.Order {
	t.Helper()
	o, _, err := f.uc.CreateOrder(context.Background(), request(productOrder))
	require.NoError(t, err)
	o, err = f.uc.Transition(context.Background(), domain.TransitionRequest{Order: domain.OrderRef{ID: o.ID}, To: domain.StateFailed, Reason: "boom"})
	require.NoError(t, err)
	return o
}

func (f flow) liveOrders(t *testing.T, productOrder string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, f.db.Table("service_orders").Where("order_id = ? AND state NOT IN ('failed','cancelled','completed')", productOrder).Count(&n).Error)
	return n
}

// The retry through the real repository: the failed order's items under the retry's externalId, the
// product order in orderId, a redelivery stores nothing.
func TestRetryFailedOrder_StoresOneOrderWithTheItemsAndAnnouncesIt(t *testing.T) {
	f := newFlow(t)
	failed := f.failed(t, "po-1")
	cmd := domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}

	require.NoError(t, f.uc.RetryFailedOrder(context.Background(), cmd))
	require.NoError(t, f.uc.RetryFailedOrder(context.Background(), cmd))

	retry, err := repository.NewRepo(f.db).FindOrder(context.Background(), domain.OrderRef{ExternalID: "po-1:retry:" + retryTicket}, false)
	require.NoError(t, err)
	assert.Equal(t, "po-1", retry.OrderID)
	assert.Equal(t, domain.StateAcknowledged, retry.State)
	require.Len(t, retry.Items, 2)
	assert.Equal(t, failed.Items[0].Characteristics, retry.Items[0].Characteristics)
	assert.Equal(t, failed.Items[0].Relationships, retry.Items[0].Relationships)
	var orders int64
	require.NoError(t, f.db.Table("service_orders").Count(&orders).Error)
	assert.EqualValues(t, 2, orders, "the failed order and its one retry")
	var acks int
	for _, row := range f.outbox(t) {
		if eventState(t, row) == "acknowledged" {
			acks++
		}
	}
	assert.Equal(t, 2, acks, "the failed order's and the retry's, once each")
}

// Two deliveries of the event at once place one order and announce it once: the first holds the
// product order's advisory lock and the order's insert at the gate, the others queue behind it.
func TestConcurrentRetriesOfOneTicketPlaceOneOrderAndOneEvent(t *testing.T) {
	const racers = 6
	db := newDB(t)
	failed := plainFlow(db).failed(t, "po-race")
	g := newGate()
	t.Cleanup(g.open)
	f := raceFlow(db, g)
	cmd := domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}

	errs := make(chan error, racers)
	start := func() {
		go func() { errs <- f.uc.RetryFailedOrder(context.Background(), cmd) }()
	}
	start()
	waitFor(t, g, "the first delivery to store the retry", func() bool { return len(g.entered) == 1 })
	for i := 1; i < racers; i++ {
		start()
	}
	waitFor(t, g, "the other deliveries to wait for the first", func() bool { return lockWaiters(t, f.db) == racers-1 })
	g.open()

	for _, err := range collect(t, g, errs, racers) {
		require.NoError(t, err)
	}
	var retries int64
	require.NoError(t, f.db.Table("service_orders").Where("external_id = ?", "po-race:retry:"+retryTicket).Count(&retries).Error)
	assert.EqualValues(t, 1, retries)
	acks := 0
	for _, row := range f.outbox(t) {
		if eventState(t, row) == "acknowledged" {
			acks++
		}
	}
	assert.Equal(t, 2, acks, "the failed order's acknowledged event and one for the retry")
}

// A retry and the cancel of its product order race: whichever wins, no service order of the product
// order is left alive (the cancel records the product order, or cancels the retry that beat it).
func TestRetryRacingTheCancelOfTheProductOrderLeavesNothingAlive(t *testing.T) {
	for i := 0; i < 5; i++ {
		f := newFlow(t)
		failed := f.failed(t, "po-race")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			assert.NoError(t, f.uc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID}))
		}()
		go func() {
			defer wg.Done()
			assert.NoError(t, f.uc.CancelForProductOrder(context.Background(), "po-race"))
		}()
		wg.Wait()

		assert.Zero(t, f.liveOrders(t, "po-race"), "a cancelled product order has no live service order")
		// A ticket resolved after the cancel retries nothing either.
		require.NoError(t, f.uc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: otherTicket, ServiceOrderID: failed.ID}))
		assert.Zero(t, f.liveOrders(t, "po-race"))
	}
}

// Deterministic form of the race above: the retry holds its transaction at the gate with the retry
// stored but not committed. The cancel of the product order must wait for it (the product order's
// advisory lock), then find the retry and cancel it, instead of recording the cancel beside a retry it
// cannot see and leaving that retry alive.
func TestTheCancelWaitsForARetryInFlightAndCancelsIt(t *testing.T) {
	db := newDB(t)
	failed := plainFlow(db).failed(t, "po-race")
	g := newGate()
	t.Cleanup(g.open)
	f := raceFlow(db, g)

	retried := make(chan error, 1)
	go func() {
		retried <- f.uc.RetryFailedOrder(context.Background(), domain.RetryCommand{TicketID: retryTicket, ServiceOrderID: failed.ID})
	}()
	waitFor(t, g, "the retry to store its order", func() bool { return len(g.entered) == 1 })
	cancelled := make(chan error, 1)
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to wait for the retry", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, retried, 1)[0])
	require.NoError(t, collect(t, g, cancelled, 1)[0])
	assert.Zero(t, f.liveOrders(t, "po-race"), "the retry was cancelled with its product order")
	var state string
	require.NoError(t, f.db.Table("service_orders").Select("state").Where("external_id = ?", "po-race:retry:"+retryTicket).Scan(&state).Error)
	assert.Equal(t, domain.StateCancelled, state)
}
