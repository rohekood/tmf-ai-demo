package publisher_test

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
	"tmf/services/service-ordering/internal/usecase"
)

const fulfilmentLimit = 30 * time.Minute

// offset is a clock the tests move: the time of `now` plus the offset.
type offset struct{ d atomic.Int64 }

func (o *offset) clock() time.Time { return now.Add(time.Duration(o.d.Load())) }

// timeoutFlow is an allocating service on the real repository whose clock the test moves.
func timeoutFlow(db *gorm.DB, pub ports.EventPublisher, clk *offset) flow {
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), pub,
		usecase.WithClock(clk.clock), usecase.WithResourceAllocation(true))
	return flow{db: db, uc: uc}
}

// staleOrder stores an order that asks for one resource order and lets it age past the limit.
func staleOrder(t *testing.T, db *gorm.DB, external string) (domain.Order, *offset) {
	t.Helper()
	clk := &offset{}
	o, _, err := timeoutFlow(db, publisher.NewOutboxPublisher(), clk).uc.CreateOrder(userCtx(), request(external))
	require.NoError(t, err)
	clk.d.Store(int64(fulfilmentLimit + time.Minute))
	return o, clk
}

func (f flow) order(t *testing.T, id string) domain.Order {
	t.Helper()
	o, err := f.uc.GetOrder(context.Background(), id)
	require.NoError(t, err)
	return o
}

// expire runs one monitor tick of the flow's service.
func (f flow) expire(ctx context.Context) (int, error) {
	return f.uc.ExpireStale(ctx, fulfilmentLimit)
}

func TestExpireStale_FailsTheOrderAndQueuesTheEventAndTheRelease(t *testing.T) {
	db := newDB(t)
	o, clk := staleOrder(t, db, "po-1")
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), clk)

	n, err := f.expire(userCtx())
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	got := f.order(t, o.ID)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "fulfilment timed out: resource allocation gave no answer within 30m0s", got.Reason)
	assert.Equal(t, domain.RequestReleased, f.requests(t, o.ID)[0].State)
	rows := f.outbox(t)
	require.Len(t, rows, 5, "acknowledged, inProgress, create, then failed and the release")
	assert.Equal(t, "failed", eventState(t, rows[3]))
	assert.Equal(t, domain.CmdResourceOrderCancel, rows[4].RoutingKey)
	assert.JSONEq(t, `{"resourceOrder":{"externalId":"`+o.ID+`:i1.2"},"cancellationReason":"`+got.Reason+`"}`, string(rows[4].Payload))

	// A second tick, a redelivery of the monitor, changes and announces nothing.
	n, err = f.expire(context.Background())
	require.NoError(t, err)
	assert.Zero(t, n)
	assert.Len(t, f.outbox(t), 5)
}

func TestExpireStale_ALateCompletedAnswerIsReleasedAgain(t *testing.T) {
	db := newDB(t)
	o, clk := staleOrder(t, db, "po-1")
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), clk)
	_, err := f.expire(context.Background())
	require.NoError(t, err)
	key := f.requests(t, o.ID)[0].ExternalID

	for i := 0; i < 2; i++ { // and its redelivery
		require.NoError(t, f.uc.ApplyResourceAnswer(context.Background(), domain.ResourceAnswer{ExternalID: key, State: domain.RequestCompleted}))
	}

	assert.Equal(t, domain.StateFailed, f.order(t, o.ID).State)
	assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 3, "the timeout's release and one per late answer")
	assert.Equal(t, 1, f.countState(t, "failed"), "no second failed event")
	assert.Zero(t, f.countState(t, "completed"))
}

// countState is how many state-changed events announced the state.
func (f flow) countState(t *testing.T, state string) int {
	t.Helper()
	n := 0
	for _, r := range f.outbox(t) {
		if r.RoutingKey == domain.EvtServiceOrderStateChanged && eventState(t, r) == state {
			n++
		}
	}
	return n
}

// The race tests hold the first racer at the gate, inside its transaction and under the order's
// row lock, and start the second only then, so the interleaving does not depend on timing.

func TestRace_ALateAnswerAgainstTheTimeoutFindsTheOrderFailedAndReleasesAgain(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := staleOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)
	key := f.requests(t, o.ID)[0].ExternalID

	tick := make(chan int, 1)
	answer := make(chan error, 1)
	go func() {
		n, _ := f.expire(context.Background())
		tick <- n
	}()
	waitFor(t, g, "the timeout to fail the order", func() bool { return len(g.entered) == 1 })
	go func() {
		answer <- f.uc.ApplyResourceAnswer(context.Background(), domain.ResourceAnswer{ExternalID: key, State: domain.RequestCompleted})
	}()
	waitFor(t, g, "the answer to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	assert.Equal(t, 1, collect(t, g, tick, 1)[0])
	require.NoError(t, collect(t, g, answer, 1)[0])
	assert.Equal(t, domain.StateFailed, f.order(t, o.ID).State, "the order is not completed behind the timeout")
	assert.Equal(t, domain.RequestReleased, f.requests(t, o.ID)[0].State)
	assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 2, "released by the timeout and once more for the late answer")
	assert.Equal(t, 1, f.countState(t, "failed"))
	assert.Zero(t, f.countState(t, "completed"))
}

func TestRace_TheAnswerHoldingTheOrderMakesTheTimeoutSkipItWithoutWaiting(t *testing.T) {
	// (the answer is the last resource order's: it starts the activation, which gets its own budget)
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := staleOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)
	key := f.requests(t, o.ID)[0].ExternalID

	answer := make(chan error, 1)
	tick := make(chan int, 1)
	go func() {
		answer <- f.uc.ApplyResourceAnswer(context.Background(), domain.ResourceAnswer{ExternalID: key, State: domain.RequestCompleted})
	}()
	waitFor(t, g, "the answer to complete the order", func() bool { return len(g.entered) == 1 })
	go func() {
		n, _ := f.expire(context.Background())
		tick <- n
	}()
	// The monitor must come back while the answer still holds the row. Waiting for the row (a
	// lock waiter) is the failure: open the gate so nothing stays held, and fail.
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
	require.NoError(t, collect(t, g, answer, 1)[0])
	assert.Equal(t, domain.StateInProgress, f.order(t, o.ID).State, "the answer won: the activation is under way")
	assert.Equal(t, domain.ActivationRequested, f.activations(t, o.ID)[0].State)
	assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCancel))
	assert.Zero(t, f.countState(t, "failed"))
}

func TestRace_TwoReplicasOfTheMonitorFailTheOrderOnce(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := staleOrder(t, db, "po-race")
	first, second := timeoutFlow(db, g, clk), timeoutFlow(db, publisher.NewOutboxPublisher(), clk)

	ticks := make(chan int, 2)
	go func() {
		n, _ := first.expire(context.Background())
		ticks <- n
	}()
	waitFor(t, g, "the first replica to fail the order", func() bool { return len(g.entered) == 1 })
	go func() {
		n, _ := second.expire(context.Background())
		ticks <- n
	}()
	// The second replica returns at once with nothing done, while the first still holds the row.
	waitFor(t, g, "the second replica to skip the held order", func() bool {
		if lockWaiters(t, first.db) > 0 {
			g.open()
			t.Error("the second replica waited for the row lock instead of skipping the order")
			return true
		}
		return len(ticks) == 1
	})
	assert.Equal(t, 0, <-ticks, "the replica that lost the race did nothing")
	g.open()

	assert.Equal(t, 1, collect(t, g, ticks, 1)[0])
	assert.Equal(t, domain.StateFailed, first.order(t, o.ID).State)
	assert.Equal(t, 1, first.countState(t, "failed"), "one failed event")
	assert.Len(t, first.commandsOf(t, domain.CmdResourceOrderCancel), 1, "one release")

}
