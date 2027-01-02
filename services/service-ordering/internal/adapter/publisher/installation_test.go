package publisher_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/core/domain"
)

const visitLimit = 30 * 24 * time.Hour

func visit(productOrder string) domain.InstallationCommand {
	return domain.InstallationCommand{OrderID: productOrder, WorkOrderID: "wo-1", CompletedAt: now}
}

// installOrder stores an order whose CFS item needs an installation visit, allocated, with its
// activation requested.
func installOrder(t *testing.T, db *gorm.DB, external string) (domain.Order, *offset) {
	t.Helper()
	clk := &offset{}
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), clk)
	r := request(external)
	r.Items[0].Characteristics = append(r.Items[0].Characteristics, domain.Characteristic{Name: domain.InstallationRequiredCharacteristic, Value: "true"})
	o, _, err := f.uc.CreateOrder(userCtx(), r)
	require.NoError(t, err)
	f.allocate(t, o.ID)
	return o, clk
}

// activate passes every activation of the order.
func (f flow) activate(t *testing.T, id string) {
	t.Helper()
	for _, a := range f.activations(t, id) {
		require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{ExternalID: a.ExternalID, State: domain.ActivationCompleted}))
	}
}

func TestInstallation_TheOrderCompletesOnlyOnceActivatedAndInstalled(t *testing.T) {
	db := newDB(t)
	o, clk := installOrder(t, db, "po-1")
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), clk)

	f.activate(t, o.ID)
	got := f.order(t, o.ID)
	assert.Equal(t, domain.StateInProgress, got.State, "activated, waiting for the visit")
	require.NotNil(t, got.AwaitingInstallationSince)
	assert.Zero(t, f.countState(t, "completed"))

	require.NoError(t, f.uc.RecordInstallation(userCtx(), visit("po-1")))
	require.NoError(t, f.uc.RecordInstallation(userCtx(), visit("po-1")), "a redelivery")

	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State)
	assert.Equal(t, 1, f.countState(t, "completed"), "one completion however often the visit is delivered")
}

func TestInstallation_AVisitBeforeTheOrderExistsOrBeforeItsActivationIsKept(t *testing.T) {
	db := newDB(t)
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), &offset{})
	require.NoError(t, f.uc.RecordInstallation(userCtx(), visit("po-1")), "no service order yet")

	o, clk := installOrder(t, db, "po-1")
	f = timeoutFlow(db, publisher.NewOutboxPublisher(), clk)
	assert.Equal(t, domain.StateInProgress, f.order(t, o.ID).State, "the visit alone does not complete it")
	f.activate(t, o.ID)

	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State)
	assert.Nil(t, f.order(t, o.ID).AwaitingInstallationSince)
	assert.Equal(t, 1, f.countState(t, "completed"))
}

func TestInstallation_ACancelOfAnOrderWaitingForTheVisitTakesItsConfigurationDown(t *testing.T) {
	db := newDB(t)
	o, clk := installOrder(t, db, "po-1")
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), clk)
	f.activate(t, o.ID)

	require.NoError(t, f.uc.CancelForProductOrder(userCtx(), "po-1"))
	// The visit that happens anyway is only logged.
	require.NoError(t, f.uc.RecordInstallation(userCtx(), visit("po-1")))

	assert.Equal(t, domain.StateCancelled, f.order(t, o.ID).State)
	assert.Len(t, f.commandsOf(t, domain.CmdServiceDeactivationCreate), 1, "the activated service is taken down")
	assert.Zero(t, f.countState(t, "completed"))
}

func TestExpireAwaitingInstallation_FailsTheOrderAndTakesItsConfigurationDown(t *testing.T) {
	db := newDB(t)
	o, clk := installOrder(t, db, "po-1")
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), clk)
	f.activate(t, o.ID)
	clk.d.Store(int64(visitLimit + time.Minute))

	n, err := f.uc.ExpireAwaitingInstallation(userCtx(), visitLimit)

	require.NoError(t, err)
	assert.Equal(t, 1, n)
	got := f.order(t, o.ID)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Contains(t, got.Reason, "no installation visit was completed")
	assert.Equal(t, 1, f.countState(t, "failed"))
	assert.Len(t, f.commandsOf(t, domain.CmdServiceDeactivationCreate), 1)
	assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 1)
}

func TestRace_TheLastActivationResultAndTheVisitTogetherCompleteTheOrderOnce(t *testing.T) {
	db := newDB(t)
	o, clk := installOrder(t, db, "po-1")
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), clk)
	key := f.activations(t, o.ID)[0].ExternalID
	release := holdOrderLock(t, db, o.ID)

	resulted, visited := make(chan error, 1), make(chan error, 1)
	go func() {
		resulted <- f.uc.ApplyActivationResult(context.Background(), domain.ActivationResult{ExternalID: key, State: domain.ActivationCompleted})
	}()
	go func() { visited <- f.uc.RecordInstallation(context.Background(), visit("po-1")) }()
	g := newGate()
	t.Cleanup(g.open)
	waitFor(t, g, "both to wait for the order's lock", func() bool { return lockWaiters(t, db) == 2 })
	release()

	require.NoError(t, collect(t, g, resulted, 1)[0])
	require.NoError(t, collect(t, g, visited, 1)[0])
	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State, "whichever came first, the other finds the order done or waiting")
	assert.Equal(t, 1, f.countState(t, "completed"))
}

func TestRace_ATimeoutHoldingTheOrderMakesALateVisitFindItFailed(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := installOrder(t, db, "po-1")
	f := timeoutFlow(db, g, clk)
	timeoutFlow(db, publisher.NewOutboxPublisher(), clk).activate(t, o.ID)
	clk.d.Store(int64(visitLimit + time.Minute))

	tick, visited := make(chan int, 1), make(chan error, 1)
	go func() {
		n, _ := f.uc.ExpireAwaitingInstallation(context.Background(), visitLimit)
		tick <- n
	}()
	waitFor(t, g, "the timeout to fail the order", func() bool { return len(g.entered) == 1 })
	go func() { visited <- f.uc.RecordInstallation(context.Background(), visit("po-1")) }()
	waitFor(t, g, "the visit to wait for the order's lock", func() bool { return lockWaiters(t, db) == 1 })
	g.open()

	assert.Equal(t, 1, collect(t, g, tick, 1)[0])
	require.NoError(t, collect(t, g, visited, 1)[0])
	assert.Equal(t, domain.StateFailed, f.order(t, o.ID).State, "the order is not completed behind the timeout")
	assert.Zero(t, f.countState(t, "completed"))
}

func TestRace_AVisitHoldingTheOrderMakesTheTimeoutSkipItWithoutWaiting(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := installOrder(t, db, "po-1")
	f := timeoutFlow(db, g, clk)
	timeoutFlow(db, publisher.NewOutboxPublisher(), clk).activate(t, o.ID)
	clk.d.Store(int64(visitLimit + time.Minute))

	visited, tick := make(chan error, 1), make(chan int, 1)
	go func() { visited <- f.uc.RecordInstallation(context.Background(), visit("po-1")) }()
	waitFor(t, g, "the visit to complete the order", func() bool { return len(g.entered) == 1 })
	go func() {
		n, _ := f.uc.ExpireAwaitingInstallation(context.Background(), visitLimit)
		tick <- n
	}()
	waitFor(t, g, "the timeout to skip the held order", func() bool {
		if lockWaiters(t, db) > 0 {
			g.open()
			t.Error("the timeout waited for the row lock instead of skipping the order")
			return true
		}
		return len(tick) == 1
	})
	g.open()

	assert.Equal(t, 0, collect(t, g, tick, 1)[0], "nothing was timed out")
	require.NoError(t, collect(t, g, visited, 1)[0])
	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State, "the visit won")
	assert.Zero(t, f.countState(t, "failed"))
}

func TestRace_ACancelHoldingTheOrderMakesTheVisitOnlyBeLogged(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := installOrder(t, db, "po-1")
	f := timeoutFlow(db, g, clk)
	timeoutFlow(db, publisher.NewOutboxPublisher(), clk).activate(t, o.ID)

	cancelled, visited := make(chan error, 1), make(chan error, 1)
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-1") }()
	waitFor(t, g, "the cancel to move the order", func() bool { return len(g.entered) == 1 })
	go func() { visited <- f.uc.RecordInstallation(context.Background(), visit("po-1")) }()
	waitFor(t, g, "the visit to wait for the order's lock", func() bool { return lockWaiters(t, db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, cancelled, 1)[0])
	require.NoError(t, collect(t, g, visited, 1)[0])
	assert.Equal(t, domain.StateCancelled, f.order(t, o.ID).State, "the order is not completed behind the cancel")
	assert.Zero(t, f.countState(t, "completed"))
	assert.Equal(t, 1, f.countState(t, "cancelled"))
}

func TestRace_AVisitHoldingTheOrderMakesTheCancelFindItCompleted(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := installOrder(t, db, "po-1")
	f := timeoutFlow(db, g, clk)
	timeoutFlow(db, publisher.NewOutboxPublisher(), clk).activate(t, o.ID)

	visited, cancelled := make(chan error, 1), make(chan error, 1)
	go func() { visited <- f.uc.RecordInstallation(context.Background(), visit("po-1")) }()
	waitFor(t, g, "the visit to complete the order", func() bool { return len(g.entered) == 1 })
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-1") }()
	waitFor(t, g, "the cancel to wait for the order's lock", func() bool { return lockWaiters(t, db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, visited, 1)[0])
	require.NoError(t, collect(t, g, cancelled, 1)[0])
	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State, "the visit won and the completed order stays")
	assert.Zero(t, f.countState(t, "cancelled"))
}
