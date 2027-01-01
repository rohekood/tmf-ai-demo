package publisher_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
)

func (f flow) activations(t *testing.T, serviceOrderID string) []domain.Activation {
	t.Helper()
	var got []domain.Activation
	require.NoError(t, repository.NewTransactionManager(f.db).Run(context.Background(), func(ctx context.Context) error {
		var err error
		got, err = repository.NewRepo(f.db).ListActivations(ctx, serviceOrderID)
		return err
	}))
	return got
}

// allocate answers every resource order of the service order completed: the activations are asked for.
func (f flow) allocate(t *testing.T, serviceOrderID string) {
	t.Helper()
	for _, r := range f.requests(t, serviceOrderID) {
		require.NoError(t, f.uc.ApplyResourceAnswer(userCtx(), domain.ResourceAnswer{ExternalID: r.ExternalID, State: domain.RequestCompleted}))
	}
}

// pass allocates the resources and then passes every activation: the order completes.
func (f flow) pass(t *testing.T, serviceOrderID string) {
	t.Helper()
	f.allocate(t, serviceOrderID)
	for _, a := range f.activations(t, serviceOrderID) {
		require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{ExternalID: a.ExternalID, State: domain.ActivationCompleted}))
	}
}

// activatingOrder stores an order whose resources are allocated, so its activation is requested,
// and lets the activation age past the limit.
func activatingOrder(t *testing.T, db *gorm.DB, external string) (domain.Order, *offset) {
	t.Helper()
	clk := &offset{}
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), clk)
	o, _, err := f.uc.CreateOrder(userCtx(), request(external))
	require.NoError(t, err)
	f.allocate(t, o.ID)
	clk.d.Store(int64(fulfilmentLimit + time.Minute))
	return o, clk
}

func TestActivation_TheCommandIsQueuedInTheTransactionOfTheLastAllocationAnswer(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
	r := twoRFS("po-1")
	r.Items[1].SpecificationType = "ResourceFacingServiceSpecification"
	o, _, err := f.uc.CreateOrder(userCtx(), r)
	require.NoError(t, err)
	reqs := f.requests(t, o.ID)
	require.NoError(t, f.uc.ApplyResourceAnswer(userCtx(), domain.ResourceAnswer{ExternalID: reqs[0].ExternalID, State: domain.RequestCompleted}))
	assert.Empty(t, f.commandsOf(t, domain.CmdServiceActivationCreate), "one of two allocated: not yet")

	require.NoError(t, f.uc.ApplyResourceAnswer(userCtx(), domain.ResourceAnswer{ExternalID: reqs[1].ExternalID, State: domain.RequestCompleted}))
	// And a redelivery of the last answer asks for nothing more.
	require.NoError(t, f.uc.ApplyResourceAnswer(userCtx(), domain.ResourceAnswer{ExternalID: reqs[1].ExternalID, State: domain.RequestCompleted}))

	cmds := f.commandsOf(t, domain.CmdServiceActivationCreate)
	require.Len(t, cmds, 2, "one per RFS item; the CFS is not activated")
	assert.JSONEq(t, `{"externalId":"`+o.ID+`:i1.2","serviceOrderId":"`+o.ID+`","itemId":"i1.2","sagaId":"saga-1",
		"serviceSpecification":{"id":"RFS_GPON","@referredType":"ResourceFacingServiceSpecification"},"serviceCharacteristic":[]}`, cmds[0])
	assert.JSONEq(t, `{"externalId":"`+o.ID+`:i2.2","serviceOrderId":"`+o.ID+`","itemId":"i2.2","sagaId":"saga-1",
		"serviceSpecification":{"id":"RFS_GPON"},"serviceCharacteristic":[]}`, cmds[1])
	acts := f.activations(t, o.ID)
	require.Len(t, acts, 2)
	assert.Equal(t, domain.ActivationRequested, acts[0].State)
	assert.Equal(t, domain.StateInProgress, f.order(t, o.ID).State)
	assert.Equal(t, 2, len(f.commandsOf(t, domain.EvtServiceOrderStateChanged)), "no state change at allocation")
	rows := f.outbox(t)
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[len(rows)-1].Headers))
}

func TestActivation_TheCommandCarriesTheItemsCharacteristics(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
	r := request("po-1")
	r.Items[1].Characteristics = []domain.Characteristic{{Name: "vlan", Value: "100"}}
	o, _, err := f.uc.CreateOrder(userCtx(), r)
	require.NoError(t, err)

	f.allocate(t, o.ID)

	assert.JSONEq(t, `{"externalId":"`+o.ID+`:i1.2","serviceOrderId":"`+o.ID+`","itemId":"i1.2","sagaId":"saga-1",
		"serviceSpecification":{"id":"RFS_GPON"},"serviceCharacteristic":[{"name":"vlan","value":"100"}]}`,
		f.commandsOf(t, domain.CmdServiceActivationCreate)[0])
}

func TestActivation_PassingResultsCompleteTheOrderAndAFailedOneFailsItWithTheReason(t *testing.T) {
	t.Run("pass", func(t *testing.T) {
		f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
		o, _, err := f.uc.CreateOrder(userCtx(), twoRFS("po-1"))
		require.NoError(t, err)

		f.pass(t, o.ID)

		got := f.order(t, o.ID)
		assert.Equal(t, domain.StateCompleted, got.State)
		assert.NotNil(t, got.CompletedAt)
		assert.Equal(t, 1, f.countState(t, "completed"))
		assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCancel))
	})
	t.Run("fail", func(t *testing.T) {
		f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
		o, _, err := f.uc.CreateOrder(userCtx(), twoRFS("po-1"))
		require.NoError(t, err)
		f.allocate(t, o.ID)
		acts := f.activations(t, o.ID)
		require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{ExternalID: acts[0].ExternalID, State: domain.ActivationCompleted}))

		require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{
			ExternalID: acts[1].ExternalID, State: domain.ActivationFailed, Reason: "post-activation test failed: no sync"}))

		got := f.order(t, o.ID)
		assert.Equal(t, domain.StateFailed, got.State)
		assert.Equal(t, "service activation failed: post-activation test failed: no sync", got.Reason)
		assert.Equal(t, 1, f.countState(t, "failed"))
		assert.Zero(t, f.countState(t, "completed"))
		assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 2, "both allocated resource orders are given back")
		assert.Equal(t, domain.ActivationFailed, f.activations(t, o.ID)[1].State)
	})
}

func TestActivation_ARestFailureCancelsTheWaitingActivationsAndALateResultIsIgnored(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
	o, _, err := f.uc.CreateOrder(userCtx(), request("po-1"))
	require.NoError(t, err)
	f.allocate(t, o.ID)

	_, err = f.uc.Transition(userCtx(), domain.TransitionRequest{Order: domain.OrderRef{ID: o.ID}, To: domain.StateFailed, Reason: "operator"})
	require.NoError(t, err)
	require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{
		ExternalID: f.activations(t, o.ID)[0].ExternalID, State: domain.ActivationCompleted}))

	assert.Equal(t, domain.StateFailed, f.order(t, o.ID).State)
	assert.Equal(t, domain.ActivationCancelled, f.activations(t, o.ID)[0].State)
	assert.Zero(t, f.countState(t, "completed"))
	undo := f.commandsOf(t, domain.CmdServiceDeactivationCreate)
	require.Len(t, undo, 1, "the configuration the late result applied is taken down")
	assert.JSONEq(t, `{"externalId":"`+o.ID+`:i1.2:undo","serviceOrderId":"`+o.ID+`","itemId":"i1.2","sagaId":"saga-1",
		"activationExternalId":"`+o.ID+`:i1.2","serviceSpecification":{"id":"RFS_GPON"}}`, undo[0])
}

func TestExpireStale_AnOrderWaitingForActivationFailsAfterTheLimitFromTheActivationRequest(t *testing.T) {
	db := newDB(t)
	o, clk := activatingOrder(t, db, "po-1")
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), clk)

	n, err := f.expire(userCtx())
	require.NoError(t, err)
	assert.Equal(t, 1, n)

	got := f.order(t, o.ID)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "fulfilment timed out: service activation gave no result within 30m0s", got.Reason)
	assert.Equal(t, domain.ActivationCancelled, f.activations(t, o.ID)[0].State)
	assert.Equal(t, domain.RequestReleased, f.requests(t, o.ID)[0].State)
	assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 1)
	n, err = f.expire(userCtx())
	require.NoError(t, err)
	assert.Zero(t, n, "a second tick finds a failed order")
}

// The races below hold the first racer at the gate, inside its transaction and under the order's
// row lock, and start the second only then.

func TestRace_ACancelHoldingTheOrderMakesALateActivationResultIgnored(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := activatingOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)
	key := f.activations(t, o.ID)[0].ExternalID

	cancelled := make(chan error, 1)
	resulted := make(chan error, 1)
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to move the order", func() bool { return len(g.entered) == 1 })
	go func() {
		resulted <- f.uc.ApplyActivationResult(context.Background(), domain.ActivationResult{ExternalID: key, State: domain.ActivationCompleted})
	}()
	waitFor(t, g, "the result to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, cancelled, 1)[0])
	require.NoError(t, collect(t, g, resulted, 1)[0])
	assert.Equal(t, domain.StateCancelled, f.order(t, o.ID).State, "the order is not completed behind the cancel")
	assert.Equal(t, domain.ActivationCancelled, f.activations(t, o.ID)[0].State)
	assert.Zero(t, f.countState(t, "completed"))
	assert.Equal(t, 1, f.countState(t, "cancelled"))
}

func TestRace_AResultHoldingTheOrderMakesTheCancelFindItCompleted(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := activatingOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)
	key := f.activations(t, o.ID)[0].ExternalID

	resulted := make(chan error, 1)
	cancelled := make(chan error, 1)
	go func() {
		resulted <- f.uc.ApplyActivationResult(context.Background(), domain.ActivationResult{ExternalID: key, State: domain.ActivationCompleted})
	}()
	waitFor(t, g, "the result to complete the order", func() bool { return len(g.entered) == 1 })
	go func() { cancelled <- f.uc.CancelForProductOrder(context.Background(), "po-race") }()
	waitFor(t, g, "the cancel to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, resulted, 1)[0])
	require.NoError(t, collect(t, g, cancelled, 1)[0])
	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State, "the result won and the completed order stays")
	assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCancel))
	assert.Zero(t, f.countState(t, "cancelled"))
}

func TestRace_ATimeoutHoldingTheOrderMakesALateActivationResultIgnored(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := activatingOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)
	key := f.activations(t, o.ID)[0].ExternalID

	tick := make(chan int, 1)
	resulted := make(chan error, 1)
	go func() {
		n, _ := f.expire(context.Background())
		tick <- n
	}()
	waitFor(t, g, "the timeout to fail the order", func() bool { return len(g.entered) == 1 })
	go func() {
		resulted <- f.uc.ApplyActivationResult(context.Background(), domain.ActivationResult{ExternalID: key, State: domain.ActivationCompleted})
	}()
	waitFor(t, g, "the result to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	assert.Equal(t, 1, collect(t, g, tick, 1)[0])
	require.NoError(t, collect(t, g, resulted, 1)[0])
	assert.Equal(t, domain.StateFailed, f.order(t, o.ID).State, "the order is not completed behind the timeout")
	assert.Equal(t, domain.ActivationCancelled, f.activations(t, o.ID)[0].State)
	assert.Equal(t, 1, f.countState(t, "failed"))
	assert.Zero(t, f.countState(t, "completed"))
}

func TestRace_AResultHoldingTheOrderMakesTheTimeoutSkipItWithoutWaiting(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := activatingOrder(t, db, "po-race")
	f := timeoutFlow(db, g, clk)
	key := f.activations(t, o.ID)[0].ExternalID

	resulted := make(chan error, 1)
	tick := make(chan int, 1)
	go func() {
		resulted <- f.uc.ApplyActivationResult(context.Background(), domain.ActivationResult{ExternalID: key, State: domain.ActivationCompleted})
	}()
	waitFor(t, g, "the result to complete the order", func() bool { return len(g.entered) == 1 })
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
	require.NoError(t, collect(t, g, resulted, 1)[0])
	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State, "the result won")
	assert.Zero(t, f.countState(t, "failed"))
}

func TestRace_ACancelHoldingTheOrderMakesTheTimeoutSkipAnActivatingOrderWithoutWaiting(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := activatingOrder(t, db, "po-race")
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

	assert.Equal(t, 0, collect(t, g, tick, 1)[0])
	require.NoError(t, collect(t, g, cancelled, 1)[0])
	assert.Equal(t, domain.StateCancelled, f.order(t, o.ID).State)
	assert.Zero(t, f.countState(t, "failed"))
}

func TestRace_ATimeoutHoldingTheOrderMakesTheCancelFindItFailed(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, clk := activatingOrder(t, db, "po-race")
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
	assert.Zero(t, f.countState(t, "cancelled"))
}

// holdOrderLock locks the order's row in a transaction of the test until the returned func commits
// it, so several results can be started and all be seen waiting for the lock.
func holdOrderLock(t *testing.T, db *gorm.DB, id string) (release func()) {
	t.Helper()
	tx := db.Begin()
	require.NoError(t, tx.Error)
	require.NoError(t, tx.Exec("SELECT 1 FROM service_orders WHERE id = ? FOR UPDATE", id).Error)
	var once sync.Once
	release = func() { once.Do(func() { require.NoError(t, tx.Commit().Error) }) }
	t.Cleanup(release)
	return release
}

func TestRace_AFailedResultHoldingTheOrderCancelsTheOtherActivationAndItsCompletedResultIsTakenDown(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	setup := timeoutFlow(db, publisher.NewOutboxPublisher(), &offset{})
	o, _, err := setup.uc.CreateOrder(userCtx(), twoRFS("po-race"))
	require.NoError(t, err)
	setup.allocate(t, o.ID)
	f := timeoutFlow(db, g, &offset{})
	acts := f.activations(t, o.ID)
	require.Len(t, acts, 2)

	failed := make(chan error, 1)
	completed := make(chan error, 1)
	go func() {
		failed <- f.uc.ApplyActivationResult(context.Background(), domain.ActivationResult{
			ExternalID: acts[1].ExternalID, State: domain.ActivationFailed, Reason: "no sync"})
	}()
	waitFor(t, g, "the failed result to fail the order", func() bool { return len(g.entered) == 1 })
	go func() {
		completed <- f.uc.ApplyActivationResult(context.Background(), domain.ActivationResult{
			ExternalID: acts[0].ExternalID, State: domain.ActivationCompleted})
	}()
	waitFor(t, g, "the completed result to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, failed, 1)[0])
	require.NoError(t, collect(t, g, completed, 1)[0])
	got := f.order(t, o.ID)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "service activation failed: no sync", got.Reason)
	assert.Equal(t, 1, f.countState(t, "failed"), "one outcome, announced once")
	assert.Zero(t, f.countState(t, "completed"))
	after := f.activations(t, o.ID)
	assert.Equal(t, domain.ActivationCancelled, after[0].State, "the other activation was cancelled under the lock")
	assert.Equal(t, domain.ActivationFailed, after[1].State)
	undo := f.commandsOf(t, domain.CmdServiceDeactivationCreate)
	require.Len(t, undo, 1, "the completed result that lost is taken down")
	assert.JSONEq(t, `{"externalId":"`+acts[0].ExternalID+`:undo","serviceOrderId":"`+o.ID+`","itemId":"i1.2","sagaId":"saga-1",
		"activationExternalId":"`+acts[0].ExternalID+`","serviceSpecification":{"id":"RFS_GPON"}}`, undo[0])
}

func TestRace_TheLastTwoCompletedResultsTogetherCompleteTheOrderOnce(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	f := timeoutFlow(db, publisher.NewOutboxPublisher(), &offset{})
	o, _, err := f.uc.CreateOrder(userCtx(), twoRFS("po-race"))
	require.NoError(t, err)
	f.allocate(t, o.ID)
	acts := f.activations(t, o.ID)
	require.Len(t, acts, 2)
	release := holdOrderLock(t, db, o.ID)

	done := make(chan error, 2)
	for _, a := range acts {
		go func() {
			done <- f.uc.ApplyActivationResult(context.Background(), domain.ActivationResult{
				ExternalID: a.ExternalID, State: domain.ActivationCompleted})
		}()
	}
	waitFor(t, g, "both results to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 2 })
	release()

	for _, err := range collect(t, g, done, 2) {
		require.NoError(t, err)
	}
	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State)
	assert.Equal(t, 1, f.countState(t, "completed"), "one completion, one state event")
	assert.Equal(t, []string{domain.ActivationCompleted, domain.ActivationCompleted},
		[]string{f.activations(t, o.ID)[0].State, f.activations(t, o.ID)[1].State})
	assert.Empty(t, f.commandsOf(t, domain.CmdServiceDeactivationCreate))
}
