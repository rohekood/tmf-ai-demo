package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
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

// raceTimeout bounds every wait of the race tests.
const raceTimeout = 30 * time.Second

// gate is an event publisher that holds every transaction that reaches it, uncommitted, until
// the test releases it. The first racer to arrive therefore keeps its insert or row lock while
// the others are started, which makes the interleaving deterministic instead of a matter of luck.
type gate struct {
	inner   *publisher.OutboxPublisher
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func newGate() *gate {
	return &gate{inner: publisher.NewOutboxPublisher(), entered: make(chan struct{}, 64), release: make(chan struct{})}
}

func (g *gate) PublishStateChanged(ctx context.Context, o domain.Order, previous string) error {
	g.entered <- struct{}{}
	select {
	case <-g.release:
	case <-time.After(raceTimeout):
		return errors.New("the test never released the gate")
	}
	return g.inner.PublishStateChanged(ctx, o, previous)
}

// PublishActivationCreate holds the transaction like a state change: the answer that completes
// the last resource order queues the activations instead of moving the order, and is the one
// that holds the order's lock at the gate.
func (g *gate) PublishActivationCreate(ctx context.Context, a domain.Activation) error {
	g.entered <- struct{}{}
	select {
	case <-g.release:
	case <-time.After(raceTimeout):
		return errors.New("the test never released the gate")
	}
	return g.inner.PublishActivationCreate(ctx, a)
}

func (g *gate) PublishResourceCreate(ctx context.Context, r domain.ResourceRequest) error {
	return g.inner.PublishResourceCreate(ctx, r)
}

func (g *gate) PublishResourceCancel(ctx context.Context, r domain.ResourceRequest, reason string) error {
	return g.inner.PublishResourceCancel(ctx, r, reason)
}

// open lets every held and future transaction go on; safe to call more than once.
func (g *gate) open() { g.once.Do(func() { close(g.release) }) }

// lockWaiters is the number of backends of the test database waiting for a lock.
func lockWaiters(t *testing.T, db *gorm.DB) int {
	t.Helper()
	var n int
	require.NoError(t, db.Raw("SELECT count(*) FROM pg_stat_activity WHERE datname = current_database() AND wait_event_type = 'Lock'").Scan(&n).Error)
	return n
}

// waitFor polls cond until it holds, failing (after opening the gate, so no transaction stays
// held) when it does not within raceTimeout.
func waitFor(t *testing.T, g *gate, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(raceTimeout)
	for !cond() {
		if time.Now().After(deadline) {
			g.open()
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// collect receives n results, failing (after opening the gate) when they do not arrive in time.
func collect[T any](t *testing.T, g *gate, ch <-chan T, n int) []T {
	t.Helper()
	out := make([]T, 0, n)
	timeout := time.After(raceTimeout)
	for len(out) < n {
		select {
		case v := <-ch:
			out = append(out, v)
		case <-timeout:
			g.open()
			t.Fatalf("timed out: %d of %d racers finished", len(out), n)
		}
	}
	return out
}

func plainFlow(db *gorm.DB) flow { return raceFlowWith(db, publisher.NewOutboxPublisher()) }

func raceFlow(db *gorm.DB, g *gate) flow { return raceFlowWith(db, g) }

func raceFlowWith(db *gorm.DB, pub ports.EventPublisher) flow {
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), pub,
		usecase.WithClock(func() time.Time { return now }))
	return flow{db: db, uc: uc}
}

func TestConcurrentDuplicateCreatesStoreOneOrderAndOneEvent(t *testing.T) {
	const racers = 8
	g := newGate()
	t.Cleanup(g.open)
	f := raceFlow(newDB(t), g)

	type result struct {
		order   domain.Order
		created bool
		err     error
	}
	results := make(chan result, racers)
	start := func() {
		go func() {
			o, created, err := f.uc.CreateOrder(context.Background(), request("po-race"))
			results <- result{o, created, err}
		}()
	}
	// The first racer inserts the order and holds its transaction at the gate; the others then
	// queue behind its uncommitted unique key.
	start()
	waitFor(t, g, "the first racer to insert", func() bool { return len(g.entered) == 1 })
	for i := 1; i < racers; i++ {
		start()
	}
	waitFor(t, g, "the other racers to wait for the first insert", func() bool {
		// A racer that already finished did not wait for the lock: it failed (or skipped the
		// insert), so stop waiting and let the assertions below report it at once.
		return lockWaiters(t, f.db) == racers-1 || len(results) > 0
	})
	g.open()

	created := 0
	var id string
	for _, r := range collect(t, g, results, racers) {
		require.NoError(t, r.err)
		if r.created {
			created++
		}
		if id == "" {
			id = r.order.ID
		}
		assert.Equal(t, id, r.order.ID, "every racer gets the one stored order")
	}
	assert.Equal(t, 1, created, "exactly one racer created the order")

	var orders int64
	require.NoError(t, f.db.Table("service_orders").Where("external_id = ?", "po-race").Count(&orders).Error)
	assert.EqualValues(t, 1, orders)
	rows := f.outbox(t)
	require.Len(t, rows, 1, "one acknowledged event")
	assert.Equal(t, domain.EvtServiceOrderStateChanged, rows[0].RoutingKey)
	assert.Equal(t, "acknowledged", eventState(t, rows[0]))
}

func TestRacingTransitionsHaveOneWinnerAndOneEvent(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, _, err := plainFlow(db).uc.CreateOrder(context.Background(), request("po-race"))
	require.NoError(t, err)
	f := raceFlow(db, g)

	targets := []domain.TransitionRequest{
		{Order: domain.OrderRef{ID: o.ID}, To: domain.StateFailed, Reason: "no capacity"},
		{Order: domain.OrderRef{ID: o.ID}, To: domain.StateCancelled, Reason: "moved"},
	}
	errs := make(chan error, len(targets))
	start := func(r domain.TransitionRequest) {
		go func() {
			_, err := f.uc.Transition(context.Background(), r)
			errs <- err
		}()
	}
	// The first racer locks the row and holds it at the gate. The second must then either wait
	// for the lock (correct) or, without the lock, reach the gate too.
	start(targets[0])
	waitFor(t, g, "the first racer to move the order", func() bool { return len(g.entered) == 1 })
	start(targets[1])
	waitFor(t, g, "the second racer to wait for the row lock", func() bool {
		return lockWaiters(t, f.db) == 1 || len(g.entered) == 2
	})
	g.open()

	var ok, invalid int
	for _, err := range collect(t, g, errs, len(targets)) {
		switch {
		case err == nil:
			ok++
		case errors.Is(err, domain.ErrInvalidTransition):
			invalid++
		default:
			t.Errorf("unexpected error: %v", err)
		}
	}
	assert.Equal(t, 1, ok, "one winner")
	assert.Equal(t, 1, invalid, "the loser finds the order already moved")

	rows := f.outbox(t)
	require.Len(t, rows, 2, "the creation and exactly one state change")
	assert.Equal(t, "failed", eventState(t, rows[1]))
}

// eventState is the order state an outbox row announces.
func eventState(t *testing.T, row repository.OutboxEventModel) string {
	t.Helper()
	var evt struct {
		ServiceOrder struct{ State string } `json:"serviceOrder"`
	}
	require.NoError(t, json.Unmarshal(row.Payload, &evt))
	return evt.ServiceOrder.State
}

// PublishCompensationAlert passes through: the alert is not staged.
func (g *gate) PublishCompensationAlert(ctx context.Context, c domain.Compensation) error {
	return g.inner.PublishCompensationAlert(ctx, c)
}

// PublishDeactivationCreate passes through: the races of a termination are not staged.
func (g *gate) PublishDeactivationCreate(ctx context.Context, a domain.Activation) error {
	return g.inner.PublishDeactivationCreate(ctx, a)
}
