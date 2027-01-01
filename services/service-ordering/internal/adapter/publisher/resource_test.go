package publisher_test

import (
	"context"
	"encoding/json"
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

func allocatingFlow(db *gorm.DB, pub ports.EventPublisher) flow {
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), pub,
		usecase.WithClock(func() time.Time { return now }), usecase.WithResourceAllocation(true))
	return flow{db: db, uc: uc}
}

// twoRFS is a decomposed order with two GPON access services (two product order items).
func twoRFS(external string) domain.OrderRequest {
	r := request(external)
	r.Items = append(r.Items, domain.ItemRequest{ID: "i2.2", ProductOrderItemID: "i2", SpecificationID: "RFS_GPON"})
	return r
}

func (f flow) requests(t *testing.T, serviceOrderID string) []domain.ResourceRequest {
	t.Helper()
	var got []domain.ResourceRequest
	require.NoError(t, repository.NewTransactionManager(f.db).Run(context.Background(), func(ctx context.Context) error {
		var err error
		got, err = repository.NewRepo(f.db).ListRequests(ctx, serviceOrderID)
		return err
	}))
	return got
}

// commandsOf returns the payloads of the outbox rows with the routing key, oldest first.
func (f flow) commandsOf(t *testing.T, key string) []string {
	t.Helper()
	var out []string
	for _, r := range f.outbox(t) {
		if r.RoutingKey == key {
			out = append(out, string(r.Payload))
		}
	}
	return out
}

func TestCreateOrder_QueuesTheResourceOrderInTheTransactionOfTheServiceOrder(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())

	o, created, err := f.uc.CreateOrder(userCtx(), request("po-1"))
	require.NoError(t, err)
	require.True(t, created)

	rows := f.outbox(t)
	require.Len(t, rows, 3)
	assert.Equal(t, []string{domain.EvtServiceOrderStateChanged, domain.EvtServiceOrderStateChanged, domain.CmdResourceOrderCreate},
		[]string{rows[0].RoutingKey, rows[1].RoutingKey, rows[2].RoutingKey})
	assert.Equal(t, "inProgress", eventState(t, rows[1]))
	// The body is the TMF652 ResourceOrder that Resource Allocation consumes
	// (docs/interfaces/resource-allocation.json): the key and one item per resource specification.
	assert.JSONEq(t, `{"externalId":"`+o.ID+`:i1.2","orderItem":[
		{"id":"1","action":"add","resource":{"resourceSpecification":{"id":"RS_PORT"}}},
		{"id":"2","action":"add","resource":{"resourceSpecification":{"id":"RS_VLAN"}}},
		{"id":"3","action":"add","resource":{"resourceSpecification":{"id":"RS_ONT"}}}]}`, string(rows[2].Payload))
	assert.JSONEq(t, `{"X-User-ID":"alice","X-Correlation-ID":"corr-1"}`, string(rows[2].Headers))
	assert.Equal(t, repository.StatusPending, rows[2].Status)

	// The redelivered command queues nothing more.
	_, created, err = f.uc.CreateOrder(userCtx(), request("po-1"))
	require.NoError(t, err)
	assert.False(t, created)
	assert.Len(t, f.outbox(t), 3)
	reqs := f.requests(t, o.ID)
	require.Len(t, reqs, 1)
	assert.Equal(t, domain.RequestRequested, reqs[0].State)
}

func TestTheWholeFlowFromCreateToCompletedAndToCompensation(t *testing.T) {
	ctx := userCtx()
	t.Run("completed", func(t *testing.T) {
		f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
		o, _, err := f.uc.CreateOrder(ctx, twoRFS("po-1"))
		require.NoError(t, err)
		reqs := f.requests(t, o.ID)
		require.Len(t, reqs, 2)

		// Out of order: the second RFS answers first, and a redelivery of an answer is harmless.
		for _, id := range []string{reqs[1].ExternalID, reqs[1].ExternalID, reqs[0].ExternalID, reqs[0].ExternalID} {
			require.NoError(t, f.uc.ApplyResourceAnswer(ctx, domain.ResourceAnswer{ExternalID: id, State: domain.RequestCompleted}))
		}

		// Allocated is not completed: the activation of each RFS item is asked for and awaited.
		assert.Equal(t, domain.StateInProgress, f.order(t, o.ID).State)
		assert.Len(t, f.commandsOf(t, domain.CmdServiceActivationCreate), 2)
		f.pass(t, o.ID)

		got, err := f.uc.GetOrder(ctx, o.ID)
		require.NoError(t, err)
		assert.Equal(t, domain.StateCompleted, got.State)
		rows := f.outbox(t)
		assert.Equal(t, "completed", eventState(t, rows[len(rows)-1]))
		assert.Len(t, f.commandsOf(t, domain.EvtServiceOrderStateChanged), 3, "acknowledged, inProgress and completed, once")
		assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCreate), 2, "one resource order per RFS item")
		assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCancel))
	})
	t.Run("failed releases the sibling", func(t *testing.T) {
		f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
		o, _, err := f.uc.CreateOrder(ctx, twoRFS("po-1"))
		require.NoError(t, err)
		reqs := f.requests(t, o.ID)
		require.NoError(t, f.uc.ApplyResourceAnswer(ctx, domain.ResourceAnswer{ExternalID: reqs[0].ExternalID, State: domain.RequestCompleted}))

		require.NoError(t, f.uc.ApplyResourceAnswer(ctx, domain.ResourceAnswer{
			ExternalID: reqs[1].ExternalID, State: domain.RequestFailed, Reason: "no free resource of RS_ONT in the pool"}))

		got, err := f.uc.GetOrder(ctx, o.ID)
		require.NoError(t, err)
		assert.Equal(t, domain.StateFailed, got.State)
		assert.Equal(t, "resource allocation failed: no free resource of RS_ONT in the pool", got.Reason)
		assert.Equal(t, []string{domain.RequestReleased, domain.RequestFailed},
			[]string{f.requests(t, o.ID)[0].State, f.requests(t, o.ID)[1].State})
		cancels := f.commandsOf(t, domain.CmdResourceOrderCancel)
		require.Len(t, cancels, 1)
		assert.JSONEq(t, `{"resourceOrder":{"externalId":"`+reqs[0].ExternalID+`"},
			"cancellationReason":"resource allocation failed: no free resource of RS_ONT in the pool"}`, cancels[0])
	})
	t.Run("cancelling an order in progress releases its resources", func(t *testing.T) {
		f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
		o, _, err := f.uc.CreateOrder(ctx, request("po-1"))
		require.NoError(t, err)

		_, err = f.uc.Transition(ctx, domain.TransitionRequest{Order: domain.OrderRef{ID: o.ID}, To: domain.StateCancelled, Reason: "customer moved"})

		require.NoError(t, err)
		cancels := f.commandsOf(t, domain.CmdResourceOrderCancel)
		require.Len(t, cancels, 1)
		assert.JSONEq(t, `{"resourceOrder":{"externalId":"`+o.ID+`:i1.2"},"cancellationReason":"customer moved"}`, cancels[0])
		assert.Equal(t, domain.RequestReleased, f.requests(t, o.ID)[0].State)
	})
}

func TestResourceCancelReasonIsCutToWhatResourceAllocationAccepts(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
	o, _, err := f.uc.CreateOrder(context.Background(), request("po-1"))
	require.NoError(t, err)
	reqs := f.requests(t, o.ID)

	require.NoError(t, repository.NewTransactionManager(f.db).Run(context.Background(), func(ctx context.Context) error {
		long := make([]rune, 300)
		for i := range long {
			long[i] = 'é'
		}
		return publisher.NewOutboxPublisher().PublishResourceCancel(ctx, reqs[0], string(long))
	}))

	var cmd struct {
		CancellationReason string `json:"cancellationReason"`
	}
	cancels := f.commandsOf(t, domain.CmdResourceOrderCancel)
	require.NoError(t, json.Unmarshal([]byte(cancels[0]), &cmd))
	assert.Len(t, []rune(cmd.CancellationReason), 256)
}

func TestResourcePublishNeedsATransaction(t *testing.T) {
	p := publisher.NewOutboxPublisher()
	assert.ErrorIs(t, p.PublishResourceCreate(context.Background(), domain.ResourceRequest{}), repository.ErrNoTransaction)
	assert.ErrorIs(t, p.PublishResourceCancel(context.Background(), domain.ResourceRequest{}, ""), repository.ErrNoTransaction)
	assert.ErrorIs(t, p.PublishActivationCreate(context.Background(), domain.Activation{}), repository.ErrNoTransaction)
	assert.ErrorIs(t, p.PublishDeactivationCreate(context.Background(), domain.Activation{}), repository.ErrNoTransaction)
	assert.ErrorIs(t, p.PublishCompensationAlert(context.Background(), domain.Compensation{}), repository.ErrNoTransaction)
}

// Deterministic races (bounded by raceTimeout): the first racer holds the service order's row lock
// at the gate, the second waits for it, then both run to the end.

func TestRace_CompletedAnswerAgainstACancelHasOneConsistentOutcome(t *testing.T) {
	t.Run("the answer wins: it starts the activation and the cancel then cancels the order, the activation and the resources", func(t *testing.T) {
		g := newGate()
		t.Cleanup(g.open)
		db := newDB(t)
		o, _, err := allocatingFlow(db, publisher.NewOutboxPublisher()).uc.CreateOrder(context.Background(), request("po-race"))
		require.NoError(t, err)
		f := allocatingFlow(db, g)
		key := f.requests(t, o.ID)[0].ExternalID

		answer := make(chan error, 1)
		cancel := make(chan error, 1)
		go func() {
			answer <- f.uc.ApplyResourceAnswer(context.Background(), domain.ResourceAnswer{ExternalID: key, State: domain.RequestCompleted})
		}()
		waitFor(t, g, "the answer to complete the order", func() bool { return len(g.entered) == 1 })
		go func() {
			_, err := f.uc.Transition(context.Background(), domain.TransitionRequest{Order: domain.OrderRef{ID: o.ID}, To: domain.StateCancelled})
			cancel <- err
		}()
		waitFor(t, g, "the cancel to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
		g.open()

		require.NoError(t, collect(t, g, answer, 1)[0])
		require.NoError(t, collect(t, g, cancel, 1)[0])
		assert.Equal(t, domain.StateCancelled, f.order(t, o.ID).State)
		assert.Len(t, f.commandsOf(t, domain.CmdServiceActivationCreate), 1, "the activation was asked for before the cancel")
		assert.Equal(t, domain.ActivationCancelled, f.activations(t, o.ID)[0].State, "so a result of it is ignored")
		assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 1, "the allocated resources are given back")
		assert.Equal(t, domain.RequestReleased, f.requests(t, o.ID)[0].State)
	})
	t.Run("the cancel wins: the late answer releases again and completes nothing", func(t *testing.T) {
		g := newGate()
		t.Cleanup(g.open)
		db := newDB(t)
		o, _, err := allocatingFlow(db, publisher.NewOutboxPublisher()).uc.CreateOrder(context.Background(), request("po-race"))
		require.NoError(t, err)
		f := allocatingFlow(db, g)
		key := f.requests(t, o.ID)[0].ExternalID

		cancel := make(chan error, 1)
		answer := make(chan error, 1)
		go func() {
			_, err := f.uc.Transition(context.Background(), domain.TransitionRequest{Order: domain.OrderRef{ID: o.ID}, To: domain.StateCancelled})
			cancel <- err
		}()
		waitFor(t, g, "the cancel to hold the order", func() bool { return len(g.entered) == 1 })
		go func() {
			answer <- f.uc.ApplyResourceAnswer(context.Background(), domain.ResourceAnswer{ExternalID: key, State: domain.RequestCompleted})
		}()
		waitFor(t, g, "the answer to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
		g.open()

		require.NoError(t, collect(t, g, cancel, 1)[0])
		require.NoError(t, collect(t, g, answer, 1)[0])
		got, err := f.uc.GetOrder(context.Background(), o.ID)
		require.NoError(t, err)
		assert.Equal(t, domain.StateCancelled, got.State, "the order is not completed behind the cancel")
		assert.Len(t, f.commandsOf(t, domain.CmdResourceOrderCancel), 2, "released with the cancel and once more for the late answer")
		last := f.outbox(t)
		assert.Equal(t, "cancelled", eventState(t, last[len(last)-3]), "no completed event follows")
	})
}

func TestRace_ASiblingsCompletedAnswerAgainstAFailureIsReleased(t *testing.T) {
	g := newGate()
	t.Cleanup(g.open)
	db := newDB(t)
	o, _, err := allocatingFlow(db, publisher.NewOutboxPublisher()).uc.CreateOrder(context.Background(), twoRFS("po-race"))
	require.NoError(t, err)
	f := allocatingFlow(db, g)
	reqs := f.requests(t, o.ID)

	failed := make(chan error, 1)
	completed := make(chan error, 1)
	go func() {
		failed <- f.uc.ApplyResourceAnswer(context.Background(), domain.ResourceAnswer{ExternalID: reqs[1].ExternalID, State: domain.RequestFailed, Reason: "empty"})
	}()
	waitFor(t, g, "the failure to hold the order", func() bool { return len(g.entered) == 1 })
	go func() {
		completed <- f.uc.ApplyResourceAnswer(context.Background(), domain.ResourceAnswer{ExternalID: reqs[0].ExternalID, State: domain.RequestCompleted})
	}()
	waitFor(t, g, "the sibling's answer to wait for the order's lock", func() bool { return lockWaiters(t, f.db) == 1 })
	g.open()

	require.NoError(t, collect(t, g, failed, 1)[0])
	require.NoError(t, collect(t, g, completed, 1)[0])
	got, err := f.uc.GetOrder(context.Background(), o.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, domain.RequestReleased, f.requests(t, o.ID)[0].State)
	cancels := f.commandsOf(t, domain.CmdResourceOrderCancel)
	require.Len(t, cancels, 2, "released by the failure and again when its resources arrived")
	for _, c := range cancels {
		assert.Contains(t, c, reqs[0].ExternalID)
	}
}
