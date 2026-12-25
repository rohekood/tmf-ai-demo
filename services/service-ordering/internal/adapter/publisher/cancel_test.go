package publisher_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/core/domain"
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
	require.NoError(t, f.uc.ApplyResourceAnswer(userCtx(), domain.ResourceAnswer{ExternalID: f.requests(t, o.ID)[0].ExternalID, State: domain.RequestCompleted}))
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

func TestRace_TheAnswerHoldingTheOrderMakesTheCancelFindItCompleted(t *testing.T) {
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
	waitFor(t, g, "the answer to complete the order", func() bool { return len(g.entered) == 1 })
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, answered, 1)[0])
	require.NoError(t, collect(t, g, cancelled, 1)[0])
	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State, "the answer won and the completed order stays")
	assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCancel))
	assert.Zero(t, f.countState(t, "cancelled"))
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
