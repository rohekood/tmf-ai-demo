package repository_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/core/ports"
	"tmf/services/service-ordering/internal/usecase"
)

// nopPublisher drops the events but remembers the deactivations: these tests look at what the
// service stores and at which activation a termination undoes, not at the outbox.
type nopPublisher struct{ deactivations *[]domain.Activation }

func (nopPublisher) PublishStateChanged(context.Context, domain.Order, string) error { return nil }
func (nopPublisher) PublishResourceCreate(context.Context, domain.ResourceRequest) error {
	return nil
}
func (nopPublisher) PublishResourceCancel(context.Context, domain.ResourceRequest, string) error {
	return nil
}
func (nopPublisher) PublishActivationCreate(context.Context, domain.Activation) error { return nil }
func (p nopPublisher) PublishDeactivationCreate(_ context.Context, a domain.Activation) error {
	*p.deactivations = append(*p.deactivations, a)
	return nil
}
func (nopPublisher) PublishCompensationAlert(context.Context, domain.Compensation) error {
	return nil
}

const (
	ticketA = "8f14e45f-ceea-467a-9575-1d1f4b2a2b11"
	ticketB = "e4da3b7f-bbce-4345-9777-2b0f0e0a1c22"
)

func fibreSale() domain.OrderRequest {
	return domain.OrderRequest{ExternalID: "ord-1", OrderID: "ord-1", SagaID: "saga-1", CustomerID: "c1", Items: []domain.ItemRequest{
		{ID: "i1.1", SpecificationID: "CFS_HSI", SpecificationType: "CustomerFacingServiceSpecification"},
		{ID: "i1.2", SpecificationID: "RFS_GPON", SpecificationType: "ResourceFacingServiceSpecification"},
	}}
}

func fibreTermination() domain.OrderRequest {
	return domain.OrderRequest{ExternalID: "term-1", OrderID: "term-1", SagaID: "saga-t", CustomerID: "c1", Items: []domain.ItemRequest{
		{ID: "1.1", Action: domain.ActionDelete, SpecificationID: "CFS_HSI", SpecificationType: "CustomerFacingServiceSpecification",
			Terminates: &domain.Target{OrderID: "ord-1", ItemID: "i1.1"}},
		{ID: "1.2", Action: domain.ActionDelete, SpecificationID: "RFS_GPON", SpecificationType: "ResourceFacingServiceSpecification",
			Terminates: &domain.Target{OrderID: "ord-1", ItemID: "i1.2"}},
	}}
}

// retriedSale stores a sale whose order failed for lack of a port, and, for every ticket, the retry
// Assurance places for it, each completed (done) or left running, all through the real repository.
type retriedSale struct {
	svc           *usecase.Service
	f             fixture
	original      domain.Order
	deactivations *[]domain.Activation
}

func newRetriedSale(t *testing.T) retriedSale {
	t.Helper()
	f := newFixture(t)
	deactivations := new([]domain.Activation)
	svc := usecase.New(f.repo, repository.NewTransactionManager(f.db), nopPublisher{deactivations},
		usecase.WithClock(func() time.Time { return t0 }), usecase.WithResourceAllocation(true))
	ctx := context.Background()
	original, _, err := svc.CreateOrder(ctx, fibreSale())
	require.NoError(t, err)
	reqs, err := f.repo.ListRequests(ctx, original.ID)
	require.NoError(t, err)
	require.Len(t, reqs, 1)
	require.NoError(t, svc.ApplyResourceAnswer(ctx, domain.ResourceAnswer{ExternalID: reqs[0].ExternalID, State: domain.RequestFailed, Reason: "no port"}))
	original, err = f.repo.FindOrder(ctx, domain.OrderRef{ID: original.ID}, false)
	require.NoError(t, err)
	require.Equal(t, domain.StateFailed, original.State)
	return retriedSale{svc: svc, f: f, original: original, deactivations: deactivations}
}

// retry places the retry for the ticket and, when done, completes its fulfilment; it returns the retry.
func (s retriedSale) retry(t *testing.T, ticket string, done bool) domain.Order {
	t.Helper()
	ctx := context.Background()
	require.NoError(t, s.svc.RetryFailedOrder(ctx, domain.RetryCommand{TicketID: ticket, ServiceOrderID: s.original.ID}))
	o, err := s.f.repo.FindOrder(ctx, domain.OrderRef{ExternalID: domain.RetryExternalID("ord-1", ticket)}, false)
	require.NoError(t, err)
	if done {
		return s.complete(t, o)
	}
	return o
}

// complete runs the fulfilment of the retry o to its end.
func (s retriedSale) complete(t *testing.T, o domain.Order) domain.Order {
	t.Helper()
	ctx := context.Background()
	{
		reqs, err := s.f.repo.ListRequests(ctx, o.ID)
		require.NoError(t, err)
		for _, r := range reqs {
			require.NoError(t, s.svc.ApplyResourceAnswer(ctx, domain.ResourceAnswer{ExternalID: r.ExternalID, State: domain.RequestCompleted}))
		}
		acts, err := s.f.repo.ListActivations(ctx, o.ID)
		require.NoError(t, err)
		for _, a := range acts {
			require.NoError(t, s.svc.ApplyActivationResult(ctx, domain.ActivationResult{ExternalID: a.ExternalID, State: domain.ActivationCompleted}))
		}
		o, err = s.f.repo.FindOrder(ctx, domain.OrderRef{ID: o.ID}, false)
		require.NoError(t, err)
		require.Equal(t, domain.StateCompleted, o.State)
	}
	return o
}

func (s retriedSale) setState(t *testing.T, id, state string) {
	t.Helper()
	require.NoError(t, s.f.db.Exec("UPDATE service_orders SET state = ? WHERE id = ?", state, id).Error)
}

// setCreatedAt stamps the creation time of the orders, which the usecase's clock made all equal.
func (s retriedSale) setCreatedAt(t *testing.T, at time.Time, ids ...string) {
	t.Helper()
	require.NoError(t, s.f.db.Exec("UPDATE service_orders SET created_at = ? WHERE id IN ?", at, ids).Error)
}

// terminate places the termination of the product and returns it with the id of the activation it
// takes down (the deactivation command's target).
func (s retriedSale) terminate(t *testing.T) (domain.Order, string) {
	t.Helper()
	ctx := context.Background()
	o, created, err := s.svc.CreateOrder(ctx, fibreTermination())
	require.NoError(t, err)
	require.True(t, created)
	target := ""
	for _, a := range *s.deactivations {
		require.Equal(t, o.ID, a.ServiceOrderID)
		target = a.TargetExternalID
	}
	return o, target
}

func (s retriedSale) activationOf(t *testing.T, o domain.Order) string {
	t.Helper()
	acts, err := s.f.repo.ListActivations(context.Background(), o.ID)
	require.NoError(t, err)
	require.Len(t, acts, 1)
	return acts[0].ExternalID
}

func TestTermination_OfAFailedOrderWithACompletedRetryTargetsTheRetryThroughTheRepository(t *testing.T) {
	s := newRetriedSale(t)
	retry := s.retry(t, ticketA, true)

	o, target := s.terminate(t)

	assert.Equal(t, domain.StateInProgress, o.State, o.Reason)
	assert.Equal(t, s.activationOf(t, retry), target, "the retry's activation is deactivated, not the failed original's (which has none)")
	reqs, err := s.f.repo.ListRequests(context.Background(), retry.ID)
	require.NoError(t, err)
	require.Len(t, reqs, 1)
	assert.Equal(t, domain.RequestCompleted, reqs[0].State)

	require.NoError(t, s.svc.ApplyActivationResult(context.Background(),
		domain.ActivationResult{ExternalID: domain.ResourceExternalID(o.ID, "1.2"), Deactivation: true, State: domain.ActivationCompleted}))
	done, err := s.f.repo.FindOrder(context.Background(), domain.OrderRef{ID: o.ID}, false)
	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, done.State)
	reqs, err = s.f.repo.ListRequests(context.Background(), retry.ID)
	require.NoError(t, err)
	assert.Equal(t, domain.RequestReleased, reqs[0].State, "the retry's resources are released")
}

func TestTermination_OfAFailedOrderWhoseRetryFailedTooHasNothingToUndoThroughTheRepository(t *testing.T) {
	s := newRetriedSale(t)
	retry := s.retry(t, ticketA, false)
	require.NoError(t, s.f.db.Exec("UPDATE service_orders SET state = ? WHERE id = ?", domain.StateFailed, retry.ID).Error)

	o, target := s.terminate(t)

	assert.Equal(t, domain.StateCompleted, o.State)
	assert.Empty(t, target)
}

func TestTermination_OfRetriesCreatedInTheSameInstantIsDeterministicThroughTheRepository(t *testing.T) {
	for run := 0; run < 6; run++ { // the ids are random, so the row order of a tie varies from run to run
		s := newRetriedSale(t)
		// RetryFailedOrder places no retry beside a live order, so the first is failed while the second is
		// placed (the state of data stored before that rule) and runs to its end afterwards.
		a := s.retry(t, ticketA, false)
		s.setState(t, a.ID, domain.StateFailed)
		b := s.retry(t, ticketB, false)
		s.setState(t, a.ID, domain.StateInProgress)
		a = s.complete(t, a)
		s.setCreatedAt(t, t0.Add(time.Minute), a.ID, b.ID)

		o, target := s.terminate(t)

		assert.Equal(t, domain.StateInProgress, o.State, o.Reason)
		assert.Equal(t, s.activationOf(t, a), target, "the completed retry beats the running one created at the same instant")
	}
}

// gateBound is how long a gate waits before it gives up and reports the test as failed: a generous
// upper bound (a loaded host is slow), never the thing a passing run waits for.
const gateBound = 60 * time.Second

type callerKey struct{}

// asCaller tags the context with the caller's name, which the gate counts.
func asCaller(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, callerKey{}, name)
}

// gate lets a fixed number of distinct callers through together: each waits at it until all have
// arrived (a caller arriving twice counts once). When blocked is set, the gate is also released as
// soon as it reports that a caller cannot arrive because the lock under test holds it back, so no
// wall-clock guess is involved; the bound only turns a hang into a failure.
type gate struct {
	t       *testing.T
	mu      sync.Mutex
	want    int
	callers map[string]struct{}
	open    chan struct{}
	blocked func() bool
}

func newGate(t *testing.T, want int, blocked func() bool) *gate {
	return &gate{t: t, want: want, callers: map[string]struct{}{}, open: make(chan struct{}), blocked: blocked}
}

func (g *gate) wait(ctx context.Context) {
	name, _ := ctx.Value(callerKey{}).(string)
	g.mu.Lock()
	g.callers[name] = struct{}{}
	if len(g.callers) == g.want {
		close(g.open)
	}
	g.mu.Unlock()
	deadline := time.After(gateBound)
	poll := time.NewTicker(10 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-g.open:
			return
		case <-deadline:
			g.t.Errorf("gate not released within %s", gateBound)
			return
		case <-poll.C:
			if g.blocked != nil && g.blocked() {
				return
			}
		}
	}
}

// advisoryKey is the pg_locks identity (classid, objid, objsubid) of the advisory lock that
// LockExternalID takes on the product order id. It is read back from a real LockExternalID call (the
// lock shows in pg_locks for the holding backend), so the test cannot drift from how the code
// computes the key.
type advisoryKey struct{ classID, objID, subID int64 }

func lockedKey(t *testing.T, f fixture, productOrderID string) advisoryKey {
	t.Helper()
	var k advisoryKey
	require.NoError(t, f.run(func(ctx context.Context) error {
		if err := f.repo.LockExternalID(ctx, productOrderID); err != nil {
			return err
		}
		tx, err := repository.WriteTx(ctx)
		if err != nil {
			return err
		}
		return tx.Raw(`SELECT classid::bigint, objid::bigint, objsubid::bigint FROM pg_locks
			WHERE locktype = 'advisory' AND granted AND pid = pg_backend_pid()
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Row().Scan(&k.classID, &k.objID, &k.subID)
	}))
	return k
}

// advisoryLockWaiting reports whether a backend of this test's database waits for the advisory lock
// on the product order id: the second retry, held back by that lock while the first is stopped at the
// gate. Other databases and other keys (the cluster is shared) do not count.
func advisoryLockWaiting(t *testing.T, f fixture, productOrderID string) func() bool {
	key := lockedKey(t, f, productOrderID)
	return func() bool {
		var n int64
		if err := f.db.Raw(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted
			AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			AND classid::bigint = ? AND objid::bigint = ? AND objsubid::bigint = ?`, key.classID, key.objID, key.subID).Scan(&n).Error; err != nil {
			t.Errorf("read pg_locks: %v", err)
			return true
		}
		return n > 0
	}
}

// overlappingRepo holds both concurrent retries at two points of the transaction, so they overlap
// whether or not the service serialises them: once both have read the failed order (before the
// advisory lock, which comes right after), and once both have listed the product order's orders (the
// check for a live order, just before the create). Without the lock both reach the second point and
// both see no live order, so both create a retry; with it the second caller waits for the lock and
// cannot arrive; the gate sees it waiting in pg_locks and lets the first go, and the second then finds the first's retry.
type overlappingRepo struct {
	ports.Repository
	failedRead, listed *gate
}

func (r overlappingRepo) FindOrder(ctx context.Context, ref domain.OrderRef, forUpdate bool) (domain.Order, error) {
	o, err := r.Repository.FindOrder(ctx, ref, forUpdate)
	if err == nil && ref.ID != "" {
		r.failedRead.wait(ctx)
	}
	return o, err
}

func (r overlappingRepo) ListOrders(ctx context.Context, f domain.OrderFilter) ([]domain.Order, int64, error) {
	orders, total, err := r.Repository.ListOrders(ctx, f)
	if err == nil {
		r.listed.wait(ctx)
	}
	return orders, total, err
}

// Two fallout tickets of one failed order resolved at once (two operators, or a redelivery beside a
// second resolution) place exactly one retry: the product order's advisory lock serialises them, and
// the second finds the first's live order. The overlap is forced (overlappingRepo), so the test fails
// on every run that lacks the lock.
func TestRetryFailedOrder_ConcurrentTicketsPlaceOneRetryThroughTheRepository(t *testing.T) {
	s := newRetriedSale(t)
	ctx := context.Background()
	tickets := []string{ticketA, ticketB}
	repo := overlappingRepo{Repository: s.f.repo, failedRead: newGate(t, len(tickets), nil), listed: newGate(t, len(tickets), advisoryLockWaiting(t, s.f, s.original.ProductOrderID()))}
	svc := usecase.New(repo, repository.NewTransactionManager(s.f.db), nopPublisher{s.deactivations},
		usecase.WithClock(func() time.Time { return t0 }), usecase.WithResourceAllocation(true))
	errs := make(chan error, len(tickets))
	for _, ticket := range tickets {
		go func() {
			errs <- svc.RetryFailedOrder(asCaller(ctx, ticket), domain.RetryCommand{TicketID: ticket, ServiceOrderID: s.original.ID})
		}()
	}
	for range tickets {
		require.NoError(t, <-errs)
	}

	orders, _, err := s.f.repo.ListOrders(ctx, domain.OrderFilter{OrderID: "ord-1", Limit: 100})
	require.NoError(t, err)
	retries := 0
	for _, o := range orders {
		if o.ID != s.original.ID {
			retries++
			assert.Equal(t, domain.StateInProgress, o.State)
		}
	}
	assert.Equal(t, 1, retries, "exactly one retry beside the failed original")
}
