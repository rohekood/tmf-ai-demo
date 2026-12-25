package publisher_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
	"tmf/services/service-ordering/internal/usecase"
)

func TestCancelForProductOrder_CancelsTheOrderAndQueuesTheEventAndTheRelease(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
	o, _, err := f.uc.CreateOrder(userCtx(), twoRFS("po-1"))
	require.NoError(t, err)
	reqs := f.requests(t, o.ID)
	require.NoError(t, f.uc.ApplyResourceAnswer(userCtx(), domain.ResourceAnswer{ExternalID: reqs[0].ExternalID, State: domain.RequestCompleted}))

	require.NoError(t, f.uc.CancelForProductOrder(userCtx(), "po-1"))

	got := f.order(t, o.ID)
	assert.Equal(t, domain.StateCancelled, got.State)
	assert.Equal(t, domain.CancellationReasonProductOrder, got.CancellationReason)
	for _, r := range f.requests(t, o.ID) {
		assert.Equal(t, domain.RequestReleased, r.State)
	}
	assert.Equal(t, 1, f.countState(t, "cancelled"))
	cancels := f.commandsOf(t, domain.CmdResourceOrderCancel)
	require.Len(t, cancels, 2, "the completed and the requested resource order are given back")
	assert.JSONEq(t, `{"resourceOrder":{"externalId":"`+reqs[0].ExternalID+`"},"cancellationReason":"the product order was cancelled"}`, cancels[0])

	// A redelivery, a final order and an unknown id queue nothing more.
	before := len(f.outbox(t))
	require.NoError(t, f.uc.CancelForProductOrder(userCtx(), "po-1"))
	require.NoError(t, f.uc.CancelForProductOrder(userCtx(), "unknown"))
	assert.Len(t, f.outbox(t), before)
}

func TestCancelForProductOrder_ACompletedOrderIsLeftAlone(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
	o, _, err := f.uc.CreateOrder(userCtx(), request("po-1"))
	require.NoError(t, err)
	f.pass(t, o.ID)
	before := len(f.outbox(t))

	require.NoError(t, f.uc.CancelForProductOrder(userCtx(), "po-1"))

	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State)
	assert.Len(t, f.outbox(t), before)
}

func TestRace_TheCancelHoldingTheOrderMakesALateAnswerReleaseAgain(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := staleOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)
	key := f.requests(t, o.ID)[0].ExternalID

	cancelled := make(chan error, 1)
	answered := make(chan error, 1)
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to move the order", func() bool { return len(g.entered) == 1 })
	go func() {
		answered <- f.uc.ApplyResourceAnswer(context.Background(), domain.ResourceAnswer{ExternalID: key, State: domain.RequestCompleted})
	}()
	waitFor(t, g, "the answer to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, cancelled, 1)[0])
	require.NoError(t, collect(t, g, answered, 1)[0])
	assert.Equal(t, domain.StateCancelled, f.order(t, o.ID).State, "the order is not completed behind the cancel")
	assert.Equal(t, domain.RequestReleased, f.requests(t, o.ID)[0].State)
	assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 2, "released by the cancel and once more for the late answer")
	assert.Zero(t, f.countState(t, "completed"))
	assert.Equal(t, 1, f.countState(t, "cancelled"))
}

func TestRace_TheAnswerHoldingTheOrderMakesTheCancelCancelTheActivationItStarted(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := staleOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)
	key := f.requests(t, o.ID)[0].ExternalID

	answered := make(chan error, 1)
	cancelled := make(chan error, 1)
	go func() {
		answered <- f.uc.ApplyResourceAnswer(context.Background(), domain.ResourceAnswer{ExternalID: key, State: domain.RequestCompleted})
	}()
	waitFor(t, g, "the answer to start the activation", func() bool { return len(g.entered) == 1 })
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, answered, 1)[0])
	require.NoError(t, collect(t, g, cancelled, 1)[0])
	assert.Equal(t, domain.StateCancelled, f.order(t, o.ID).State, "the order is not complete until the activation passes: the cancel wins")
	assert.Equal(t, domain.ActivationCancelled, f.activations(t, o.ID)[0].State)
	assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 1, "the allocated resources are given back")
	assert.Equal(t, 1, f.countState(t, "cancelled"))
}

func TestRace_TheCancelHoldingTheOrderMakesTheTimeoutSkipItWithoutWaiting(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := staleOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)

	cancelled := make(chan error, 1)
	tick := make(chan int, 1)
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to move the order", func() bool { return len(g.entered) == 1 })
	go func() {
		n, _ := f.expire(context.Background())
		tick <- n
	}()
	waitFor(t, g, "the timeout to skip the held order", func() bool {
		if lockWaiters(t, f.db) > 0 {
			g.open()
			t.Error("the timeout waited for the row lock instead of skipping the order")
			return true
		}
		return len(tick) == 1
	})
	g.open()

	assert.Equal(t, 0, collect(t, g, tick, 1)[0], "nothing was timed out")
	require.NoError(t, collect(t, g, cancelled, 1)[0])
	assert.Equal(t, domain.StateCancelled, f.order(t, o.ID).State)
	assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 1, "one release")
	assert.Zero(t, f.countState(t, "failed"))
}

func TestRace_TheTimeoutHoldingTheOrderMakesTheCancelFindItFailed(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := staleOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)

	tick := make(chan int, 1)
	cancelled := make(chan error, 1)
	go func() {
		n, _ := f.expire(context.Background())
		tick <- n
	}()
	waitFor(t, g, "the timeout to fail the order", func() bool { return len(g.entered) == 1 })
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	assert.Equal(t, 1, collect(t, g, tick, 1)[0])
	require.NoError(t, collect(t, g, cancelled, 1)[0])
	assert.Equal(t, domain.StateFailed, f.order(t, o.ID).State, "a failed order stays failed")
	assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 1, "released once, by the timeout")
	assert.Zero(t, f.countState(t, "cancelled"))
}

func TestCancelBeforeCreate_TheLaterCreateStoresACancelledOrderAndNothingIsRequested(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())

	require.NoError(t, f.uc.CancelForProductOrder(userCtx(), "po-early"))
	require.NoError(t, f.uc.CancelForProductOrder(userCtx(), "po-early"), "a redelivered cancel is harmless")
	o, created, err := f.uc.CreateOrder(userCtx(), request("po-early"))

	require.NoError(t, err)
	assert.True(t, created)
	got := f.order(t, o.ID)
	assert.Equal(t, domain.StateCancelled, got.State)
	assert.Equal(t, domain.CancellationReasonProductOrder, got.CancellationReason)
	assert.Empty(t, f.requests(t, o.ID), "no resource order was asked for")
	assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCreate))
	assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCancel), "so there is nothing to give back")
	assert.Equal(t, 1, f.countState(t, "acknowledged"))
	assert.Equal(t, 1, f.countState(t, "cancelled"))
	assert.Zero(t, f.countState(t, "inProgress"))
	var items []string
	require.NoError(t, f.db.Table("service_order_items").Where("service_order_id = ?", o.ID).Pluck("state", &items).Error)
	assert.Equal(t, []string{"cancelled", "cancelled"}, items)

	// An order of another product order is created and fulfilled as usual.
	other, _, err := f.uc.CreateOrder(userCtx(), request("po-other"))
	require.NoError(t, err)
	assert.Equal(t, domain.StateInProgress, f.order(t, other.ID).State)
}

// holdingRepo holds the cancel's transaction, uncommitted and under the external id's lock, at the
// moment it records that no service order exists.
type holdingRepo struct {
	ports.Repository
	g *gate
}

func (h holdingRepo) RecordProductCancel(ctx context.Context, externalID string, at time.Time) error {
	h.g.entered <- struct{}{}
	select {
	case <-h.g.release:
	case <-time.After(raceTimeout):
		return errors.New("the test never released the gate")
	}
	return h.Repository.RecordProductCancel(ctx, externalID, at)
}

func TestRace_ACancelThatFoundNoOrderMakesTheCreateWaitAndHonourIt(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	svc := usecase.New(holdingRepo{repository.NewRepo(db), g}, repository.NewTransactionManager(db), g,
		usecase.WithClock(func() time.Time { return now }), usecase.WithResourceAllocation(true))
	f := flow{db: db, uc: svc}

	cancelled := make(chan error, 1)
	created := make(chan error, 1)
	var order domain.Order
	go func() { cancelled <- svc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to find no service order", func() bool { return len(g.entered) == 1 })
	go func() {
		var err error
		order, _, err = svc.CreateOrder(context.Background(), request("po-race"))
		created <- err
	}()
	waitFor(t, g, "the create to wait for the external id's lock", func() bool { return lockWaiters(t, db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, cancelled, 1)[0])
	require.NoError(t, collect(t, g, created, 1)[0])
	assert.Equal(t, domain.StateCancelled, f.order(t, order.ID).State, "the cancel that overtook the create is not lost")
	assert.Zero(t, f.countState(t, "inProgress"))
	assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCreate))
}

func TestRace_ACreateHoldingTheExternalIDMakesTheCancelWaitAndThenCancelTheOrder(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	f := timeoutFlow(db, g, &offset{})

	created := make(chan error, 1)
	cancelled := make(chan error, 1)
	var order domain.Order
	go func() {
		var err error
		order, _, err = f.uc.CreateOrder(context.Background(), request("po-race"))
		created <- err
	}()
	waitFor(t, g, "the create to store the order", func() bool { return len(g.entered) == 1 })
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to wait for the external id's lock", func() bool { return lockWaiters(t, db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, created, 1)[0])
	require.NoError(t, collect(t, g, cancelled, 1)[0])
	got := f.order(t, order.ID)
	assert.Equal(t, domain.StateCancelled, got.State, "the cancel found the order the create stored")
	assert.Equal(t, domain.RequestReleased, f.requests(t, order.ID)[0].State, "and gave its resources back")
	assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 1)
	var recorded int64
	require.NoError(t, db.Table("cancelled_product_orders").Count(&recorded).Error)
	assert.Zero(t, recorded, "nothing to remember: the order existed")
}
