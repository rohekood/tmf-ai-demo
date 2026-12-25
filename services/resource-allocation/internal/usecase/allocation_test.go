package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/resource-allocation/internal/core/domain"
	"tmf/services/resource-allocation/internal/core/ports"
	"tmf/services/resource-allocation/internal/usecase"
)

var (
	now     = time.Date(2026, 12, 28, 9, 0, 0, 0, time.UTC)
	errBoom = errors.New("boom")
)

// fakeRepo is an in-memory repository: one pool of two ports and an order store.
type fakeRepo struct {
	ports.Repository // unused methods panic

	specsErr, createErr, allocErr, findErr, releaseErr error
	free                                               []string
	orders                                             map[string]domain.Order
	created, released                                  []domain.Order
	// existing, when set, is returned by CreateOrder as the stored order of the external id.
	existing *domain.Order
	// specKnown makes GetSpecification succeed; pool, when set, is what GetPool reads.
	specKnown bool
	pool      *domain.Pool
	// The pool administration: what the calls got and what they answer.
	listed                     domain.PoolResourceFilter
	added                      []string
	retired                    []string
	listErr, addErr, retireErr error
	retiredAt                  time.Time
}

func newFakeRepo(free ...string) *fakeRepo {
	return &fakeRepo{free: free, orders: map[string]domain.Order{}}
}

func (f *fakeRepo) ListSpecifications(context.Context) ([]domain.Specification, error) {
	return []domain.Specification{{ID: "RS_PORT"}, {ID: "RS_VLAN"}}, f.specsErr
}
func (f *fakeRepo) GetSpecification(_ context.Context, id string) (domain.Specification, error) {
	if f.specKnown {
		if id != "RS_PORT" {
			return domain.Specification{}, domain.ErrNotFound
		}
		return domain.Specification{ID: id}, nil
	}
	return domain.Specification{ID: id}, errBoom
}
func (f *fakeRepo) ListPools(context.Context) ([]domain.Pool, error) { return nil, errBoom }
func (f *fakeRepo) GetPool(_ context.Context, id string) (domain.Pool, error) {
	if f.pool != nil {
		p := *f.pool
		p.SpecificationID = id
		return p, nil
	}
	return domain.Pool{SpecificationID: id}, errBoom
}
func (f *fakeRepo) ListPoolResources(_ context.Context, id string, fl domain.PoolResourceFilter) ([]domain.PoolResource, int64, error) {
	f.listed = fl
	return []domain.PoolResource{{ID: "r1", SpecificationID: id}}, 5, f.listErr
}
func (f *fakeRepo) AddPoolResource(_ context.Context, id, value string) (domain.PoolResource, error) {
	f.added = append(f.added, value)
	return domain.PoolResource{ID: "r-" + value, SpecificationID: id, Value: value}, f.addErr
}
func (f *fakeRepo) RetirePoolResource(_ context.Context, id, rid string, at time.Time) (domain.PoolResource, error) {
	f.retired, f.retiredAt = append(f.retired, rid), at
	return domain.PoolResource{ID: rid, SpecificationID: id, Value: "v", RetiredAt: &at}, f.retireErr
}
func (f *fakeRepo) ListOrders(_ context.Context, fl domain.OrderFilter) ([]domain.Order, int64, error) {
	return []domain.Order{{ExternalID: fl.ExternalID}}, 7, errBoom
}

func (f *fakeRepo) CreateOrder(_ context.Context, o domain.Order) (domain.Order, bool, error) {
	if f.createErr != nil {
		return domain.Order{}, false, f.createErr
	}
	if f.existing != nil {
		return *f.existing, false, nil
	}
	f.created = append(f.created, o)
	f.orders[o.ID] = o
	return o, true, nil
}

func (f *fakeRepo) Allocate(_ context.Context, _, spec string, _ time.Time) (domain.Allocation, error) {
	if f.allocErr != nil {
		return domain.Allocation{}, f.allocErr
	}
	if spec != "RS_PORT" || len(f.free) == 0 {
		return domain.Allocation{}, domain.ErrPoolExhausted
	}
	v := f.free[0]
	f.free = f.free[1:]
	return domain.Allocation{ID: "id-" + v, Value: v}, nil
}

func (f *fakeRepo) FindOrder(_ context.Context, ref domain.OrderRef, _ bool) (domain.Order, error) {
	if f.findErr != nil {
		return domain.Order{}, f.findErr
	}
	for _, o := range f.orders {
		if o.ID == ref.ID || o.ExternalID == ref.ExternalID {
			return o, nil
		}
	}
	return domain.Order{}, domain.ErrNotFound
}

func (f *fakeRepo) Release(_ context.Context, o domain.Order) error {
	f.released = append(f.released, o)
	return f.releaseErr
}

type fakeTM struct{ runs int }

func (t *fakeTM) Run(ctx context.Context, fn func(context.Context) error) error {
	t.runs++
	return fn(ctx)
}

type fakePub struct {
	err    error
	events []string
	orders []domain.Order
}

func (p *fakePub) record(kind string, o domain.Order) error {
	p.events, p.orders = append(p.events, kind), append(p.orders, o)
	return p.err
}
func (p *fakePub) PublishOrderCompleted(_ context.Context, o domain.Order) error {
	return p.record("completed", o)
}
func (p *fakePub) PublishOrderFailed(_ context.Context, o domain.Order) error {
	return p.record("failed", o)
}
func (p *fakePub) PublishOrderCancelled(_ context.Context, o domain.Order) error {
	return p.record("cancelled", o)
}

type rig struct {
	repo *fakeRepo
	tm   *fakeTM
	pub  *fakePub
	svc  *usecase.Service
}

func newRig(free ...string) rig {
	r := rig{repo: newFakeRepo(free...), tm: &fakeTM{}, pub: &fakePub{}}
	r.svc = usecase.New(r.repo, r.tm, r.pub, usecase.WithClock(func() time.Time { return now }))
	return r
}

func request(external string, specs ...string) domain.OrderRequest {
	r := domain.OrderRequest{ExternalID: external}
	for _, s := range specs {
		r.Items = append(r.Items, domain.ItemRequest{SpecificationID: s})
	}
	return r
}

func TestNew_DefaultsTheClock(t *testing.T) {
	svc := usecase.New(newFakeRepo("P1"), &fakeTM{}, &fakePub{})
	o, _, err := svc.CreateOrder(context.Background(), request("x", "RS_PORT"))
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now(), o.CreatedAt, time.Minute)
}

func TestCreateOrder_AllocatesEveryItemAndRecordsTheCompletedEvent(t *testing.T) {
	r := newRig("P1", "P2")

	o, created, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT", "RS_PORT"))

	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, domain.StateCompleted, o.State)
	assert.Equal(t, now, o.CreatedAt)
	require.Len(t, o.Items, 2)
	assert.Equal(t, "P1", o.Items[0].Resource.Value)
	assert.Equal(t, "P2", o.Items[1].Resource.Value)
	assert.Equal(t, []string{"completed"}, r.pub.events)
	assert.Equal(t, o, r.pub.orders[0], "the event carries the allocations")
	assert.Equal(t, 1, r.tm.runs, "one transaction")
}

func TestCreateOrder_ARepeatedExternalIDChangesNothing(t *testing.T) {
	r := newRig("P1")
	stored := domain.NewOrder(request("rfs-1", "RS_PORT"), now)
	r.repo.existing = &stored

	o, created, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, stored, o)
	assert.Equal(t, []string{"P1"}, r.repo.free, "nothing was allocated")
	assert.Empty(t, r.pub.events, "and no event recorded")
}

func TestCreateOrder_AnExhaustedPoolStoresAFailedOrderThatHoldsNothing(t *testing.T) {
	r := newRig("P1")

	o, created, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT", "RS_VLAN"))

	require.NoError(t, err)
	assert.True(t, created, "the failed order is new")
	assert.Equal(t, domain.StateFailed, o.State)
	assert.Equal(t, "no free resource of RS_VLAN in the pool", o.Reason, "the item that found its pool empty")
	assert.Equal(t, "no free resource of RS_VLAN in the pool", o.Items[1].Reason)
	assert.Empty(t, o.Items[0].Reason)
	for _, it := range o.Items {
		assert.Nil(t, it.Resource)
	}
	assert.Equal(t, []string{"failed"}, r.pub.events)
	assert.Equal(t, 2, r.tm.runs, "the allocation attempt and the failure are two transactions")
	assert.Equal(t, o.ID, r.repo.created[len(r.repo.created)-1].ID)
}

func TestCreateOrder_AFailureStoredMeanwhileByAConcurrentRequestWins(t *testing.T) {
	r := newRig()
	winner := domain.NewOrder(request("rfs-1", "RS_PORT"), now)
	winner.Fail(0, "from the other request", now)
	// The first transaction finds the pool empty; the second finds the external id taken.
	calls := 0
	svc := usecase.New(&racingRepo{fakeRepo: r.repo, winner: winner, calls: &calls}, r.tm, r.pub, usecase.WithClock(func() time.Time { return now }))

	o, created, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, winner, o)
	assert.Empty(t, r.pub.events)
}

// racingRepo stores the order of the first CreateOrder and answers the second (the failure) with
// the order a concurrent request stored.
type racingRepo struct {
	*fakeRepo
	winner domain.Order
	calls  *int
}

func (r *racingRepo) CreateOrder(ctx context.Context, o domain.Order) (domain.Order, bool, error) {
	*r.calls++
	if *r.calls == 2 {
		return r.winner, false, nil
	}
	return r.fakeRepo.CreateOrder(ctx, o)
}

func TestCreateOrder_Failures(t *testing.T) {
	t.Run("invalid request", func(t *testing.T) {
		_, _, err := newRig().svc.CreateOrder(context.Background(), request(""))
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	})
	t.Run("catalog unreadable", func(t *testing.T) {
		r := newRig("P1")
		r.repo.specsErr = errBoom
		_, _, err := r.svc.CreateOrder(context.Background(), request("x", "RS_PORT"))
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("unknown specification", func(t *testing.T) {
		r := newRig("P1")
		_, _, err := r.svc.CreateOrder(context.Background(), request("x", "RS_PORT", "RS_GHOST"))
		require.ErrorIs(t, err, domain.ErrInvalidRequest)
		assert.ErrorContains(t, err, `"RS_GHOST" is not in the catalog`)
		assert.Zero(t, r.tm.runs, "nothing was started")
	})
	t.Run("order not stored", func(t *testing.T) {
		r := newRig("P1")
		r.repo.createErr = errBoom
		_, _, err := r.svc.CreateOrder(context.Background(), request("x", "RS_PORT"))
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("allocation fails otherwise", func(t *testing.T) {
		r := newRig("P1")
		r.repo.allocErr = errBoom
		_, _, err := r.svc.CreateOrder(context.Background(), request("x", "RS_PORT"))
		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, r.pub.events, "a database failure is no failed order: the command is retried")
	})
	t.Run("event not recorded", func(t *testing.T) {
		r := newRig("P1")
		r.pub.err = errBoom
		_, _, err := r.svc.CreateOrder(context.Background(), request("x", "RS_PORT"))
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("failed order not stored", func(t *testing.T) {
		r := newRig()
		calls := 0
		svc := usecase.New(&failingSecond{fakeRepo: r.repo, calls: &calls}, &fakeTM{}, r.pub)
		_, _, err := svc.CreateOrder(context.Background(), request("x", "RS_PORT"))
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("failed event not recorded", func(t *testing.T) {
		r := newRig()
		r.pub.err = errBoom
		_, _, err := r.svc.CreateOrder(context.Background(), request("x", "RS_PORT"))
		assert.ErrorIs(t, err, errBoom)
	})
}

// contendedRepo fails the first n allocations as contended (a deadlock victim, a wait timed out).
type contendedRepo struct {
	*fakeRepo
	n int
}

func (r *contendedRepo) Allocate(ctx context.Context, uid, spec string, at time.Time) (domain.Allocation, error) {
	if r.n > 0 {
		r.n--
		return domain.Allocation{}, domain.ErrAllocationContended
	}
	return r.fakeRepo.Allocate(ctx, uid, spec, at)
}

func TestCreateOrder_ARoundLostToContentionIsRunAgainNotFailed(t *testing.T) {
	r := newRig("P1", "P2")
	svc := usecase.New(&contendedRepo{fakeRepo: r.repo, n: 2}, r.tm, r.pub, usecase.WithClock(func() time.Time { return now }))

	o, created, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT", "RS_PORT"))

	require.NoError(t, err)
	assert.True(t, created)
	assert.Equal(t, domain.StateCompleted, o.State)
	assert.Equal(t, []string{"completed"}, r.pub.events)
	assert.Equal(t, 3, r.tm.runs, "two lost attempts and the one that completed")
	assert.Equal(t, "P1", o.Items[0].Resource.Value)
	assert.Equal(t, "P2", o.Items[1].Resource.Value)
}

func TestCreateOrder_ContentionThatPersistsIsAnErrorNeverAFailedOrder(t *testing.T) {
	r := newRig("P1")
	svc := usecase.New(&contendedRepo{fakeRepo: r.repo, n: 99}, r.tm, r.pub)

	_, _, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

	require.ErrorIs(t, err, domain.ErrAllocationContended)
	assert.Equal(t, 3, r.tm.runs, "three attempts, no failure transaction")
	assert.Empty(t, r.pub.events)
}

// waitingRepo blocks every allocation until its context ends, as a wait for a contender does, and
// then fails with err (the context's own error when nil).
type waitingRepo struct {
	*fakeRepo
	err error
}

func (r *waitingRepo) Allocate(ctx context.Context, _, _ string, _ time.Time) (domain.Allocation, error) {
	<-ctx.Done()
	if r.err != nil {
		return domain.Allocation{}, r.err
	}
	return domain.Allocation{}, ctx.Err()
}

func TestCreateOrder_ABudgetSpentWaitingIsContendedNeverAFailedOrder(t *testing.T) {
	for name, tc := range map[string]struct{ err error }{
		"the wait is cut by the budget":       {nil},
		"the wait reports its own contention": {domain.ErrAllocationContended},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig("P1")
			svc := usecase.New(&waitingRepo{fakeRepo: r.repo, err: tc.err}, r.tm, r.pub, usecase.WithContentionBudget(30*time.Millisecond))

			start := time.Now()
			_, _, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

			require.ErrorIs(t, err, domain.ErrAllocationContended)
			assert.Less(t, time.Since(start), 5*time.Second)
			assert.Equal(t, 1, r.tm.runs, "no further attempt once the budget is spent")
			assert.Empty(t, r.pub.events, "no failed order")
		})
	}
}

func TestCreateOrder_AnExhaustedPoolIsStillAVerdictWhenTheBudgetRunsOut(t *testing.T) {
	r := newRig("P1")
	svc := usecase.New(&waitingRepo{fakeRepo: r.repo, err: domain.ErrPoolExhausted}, r.tm, r.pub, usecase.WithContentionBudget(20*time.Millisecond))

	o, _, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, o.State)
}

func TestCreateOrder_ADeliveryThatEndsFirstIsNotReportedAsContention(t *testing.T) {
	r := newRig("P1")
	svc := usecase.New(&waitingRepo{fakeRepo: r.repo}, r.tm, r.pub, usecase.WithContentionBudget(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, _, err := svc.CreateOrder(ctx, request("rfs-1", "RS_PORT"))

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotErrorIs(t, err, domain.ErrAllocationContended)
}

// failingSecond fails the second CreateOrder, the one that stores the failed order.
type failingSecond struct {
	*fakeRepo
	calls *int
}

func (r *failingSecond) CreateOrder(ctx context.Context, o domain.Order) (domain.Order, bool, error) {
	*r.calls++
	if *r.calls == 2 {
		return domain.Order{}, false, errBoom
	}
	return r.fakeRepo.CreateOrder(ctx, o)
}

func TestCancelOrder_ReleasesACompletedOrderAndRecordsTheEvent(t *testing.T) {
	r := newRig("P1")
	o, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
	require.NoError(t, err)
	r.pub.events = nil

	got, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ExternalID: "rfs-1"}, Reason: "moved"})

	require.NoError(t, err)
	assert.Equal(t, domain.StateCancelled, got.State)
	assert.Equal(t, "moved", got.CancellationReason)
	assert.Equal(t, o.ID, got.ID)
	require.Len(t, r.repo.released, 1)
	assert.Equal(t, got, r.repo.released[0])
	assert.Equal(t, []string{"cancelled"}, r.pub.events)
	assert.Equal(t, "P1", got.Items[0].Resource.Value, "the allocation is kept on the cancelled order")
}

func TestCancelOrder_IsIdempotentAndIgnoresAnOrderThatHoldsNothing(t *testing.T) {
	r := newRig()
	failed, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
	require.NoError(t, err)
	require.Equal(t, domain.StateFailed, failed.State)
	r.pub.events = nil

	got, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ID: failed.ID}})

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State, "nothing to release: the order is unchanged")
	assert.Empty(t, r.repo.released)
	assert.Empty(t, r.pub.events)
}

func TestCancelOrder_Failures(t *testing.T) {
	ref := domain.CancelRequest{Order: domain.OrderRef{ExternalID: "rfs-1"}}
	t.Run("invalid", func(t *testing.T) {
		_, err := newRig().svc.CancelOrder(context.Background(), domain.CancelRequest{})
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	})
	t.Run("unknown order", func(t *testing.T) {
		_, err := newRig().svc.CancelOrder(context.Background(), ref)
		assert.ErrorIs(t, err, domain.ErrNotFound)
	})
	t.Run("lookup fails", func(t *testing.T) {
		r := newRig()
		r.repo.findErr = errBoom
		_, err := r.svc.CancelOrder(context.Background(), ref)
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("release fails", func(t *testing.T) {
		r := newRig("P1")
		_, _, _ = r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
		r.repo.releaseErr = errBoom
		_, err := r.svc.CancelOrder(context.Background(), ref)
		assert.ErrorIs(t, err, errBoom)
	})
	t.Run("event not recorded", func(t *testing.T) {
		r := newRig("P1")
		_, _, _ = r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
		r.pub.err = errBoom
		_, err := r.svc.CancelOrder(context.Background(), ref)
		assert.ErrorIs(t, err, errBoom)
	})
}

func TestReads_AreDelegatedToTheRepository(t *testing.T) {
	r := newRig()
	ctx := context.Background()

	_, err := r.svc.GetOrder(ctx, "x")
	assert.ErrorIs(t, err, domain.ErrNotFound)
	orders, total, err := r.svc.ListOrders(ctx, domain.OrderFilter{ExternalID: "e"})
	assert.ErrorIs(t, err, errBoom)
	assert.EqualValues(t, 7, total)
	assert.Equal(t, "e", orders[0].ExternalID)
	specs, err := r.svc.ListSpecifications(ctx)
	require.NoError(t, err)
	assert.Len(t, specs, 2)
	s, err := r.svc.GetSpecification(ctx, "RS_PORT")
	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, "RS_PORT", s.ID)
	_, err = r.svc.ListPools(ctx)
	assert.ErrorIs(t, err, errBoom)
	p, err := r.svc.GetPool(ctx, "RS_VLAN")
	assert.ErrorIs(t, err, errBoom)
	assert.Equal(t, "RS_VLAN", p.SpecificationID)
}

// captureLog routes the default logger to a buffer for the test.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestPoolResources_AreListedAfterTheSpecificationIsChecked(t *testing.T) {
	r := newRig()
	r.repo.specKnown = true

	got, total, err := r.svc.ListPoolResources(context.Background(), "RS_PORT", domain.PoolResourceFilter{State: "free", Limit: 3})

	require.NoError(t, err)
	assert.EqualValues(t, 5, total)
	assert.Equal(t, "RS_PORT", got[0].SpecificationID)
	assert.Equal(t, domain.PoolResourceFilter{State: "free", Limit: 3}, r.repo.listed)

	_, _, err = r.svc.ListPoolResources(context.Background(), "RS_GHOST", domain.PoolResourceFilter{})
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, _, err = r.svc.ListPoolResources(context.Background(), "RS_PORT", domain.PoolResourceFilter{State: "x"})
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	r.repo.listErr = errBoom
	_, _, err = r.svc.ListPoolResources(context.Background(), "RS_PORT", domain.PoolResourceFilter{})
	assert.ErrorIs(t, err, errBoom)
}

func TestAddPoolResource_StoresTheTrimmedValueInATransaction(t *testing.T) {
	r := newRig()
	r.repo.specKnown = true
	logs := captureLog(t)

	got, err := r.svc.AddPoolResource(context.Background(), "RS_PORT", "  OLT-02/1/1 ")

	require.NoError(t, err)
	assert.Equal(t, "OLT-02/1/1", got.Value)
	assert.Equal(t, []string{"OLT-02/1/1"}, r.repo.added)
	assert.Equal(t, 1, r.tm.runs)
	assert.Contains(t, logs.String(), "pool resource added")
}

func TestAddPoolResource_Failures(t *testing.T) {
	ctx := context.Background()
	t.Run("invalid value", func(t *testing.T) {
		r := newRig()
		_, err := r.svc.AddPoolResource(ctx, "RS_PORT", " ")
		assert.ErrorIs(t, err, domain.ErrInvalidRequest)
		assert.Zero(t, r.tm.runs)
	})
	t.Run("unknown specification", func(t *testing.T) {
		r := newRig()
		r.repo.specKnown = true
		_, err := r.svc.AddPoolResource(ctx, "RS_GHOST", "x")
		assert.ErrorIs(t, err, domain.ErrNotFound)
		assert.Zero(t, r.tm.runs)
	})
	t.Run("already in the pool", func(t *testing.T) {
		r := newRig()
		r.repo.specKnown = true
		r.repo.addErr = domain.ErrConflict
		_, err := r.svc.AddPoolResource(ctx, "RS_PORT", "x")
		assert.ErrorIs(t, err, domain.ErrConflict)
	})
}

func TestRetirePoolResource_StampsTheClockAndChecksTheCapacity(t *testing.T) {
	r := newRig()
	r.repo.pool = &domain.Pool{Total: 5, Allocated: 4}
	logs := captureLog(t)

	got, err := r.svc.RetirePoolResource(context.Background(), "RS_PORT", "r1")

	require.NoError(t, err)
	assert.True(t, got.Retired())
	assert.Equal(t, []string{"r1"}, r.repo.retired)
	assert.Equal(t, now, r.repo.retiredAt)
	assert.Contains(t, logs.String(), "pool resource retired")
	assert.Contains(t, logs.String(), `msg="resource pool low"`, "one of five free is 20%")
}

func TestRetirePoolResource_Failures(t *testing.T) {
	r := newRig()
	r.repo.retireErr = domain.ErrNotFound
	_, err := r.svc.RetirePoolResource(context.Background(), "RS_PORT", "r1")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCapacityAlert_WarnsWhenAnAllocationLeavesAPoolLow(t *testing.T) {
	logs := captureLog(t)
	r := newRig("P1", "P2")
	r.repo.pool = &domain.Pool{Total: 8, Allocated: 7}

	_, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT", "RS_PORT"))

	require.NoError(t, err)
	out := logs.String()
	assert.Equal(t, 1, strings.Count(out, "resource pool low"), "once per pool, not per item")
	assert.Contains(t, out, "specification=RS_PORT")
	assert.Contains(t, out, "available=1")
	assert.Contains(t, out, "thresholdPercent=20")
}

func TestCapacityAlert_IsQuietWithPlentyLeftForARepeatAndForAFailedOrder(t *testing.T) {
	ctx := context.Background()
	t.Run("plenty left", func(t *testing.T) {
		logs := captureLog(t)
		r := newRig("P1")
		r.repo.pool = &domain.Pool{Total: 8, Allocated: 2}
		_, _, err := r.svc.CreateOrder(ctx, request("rfs-1", "RS_PORT"))
		require.NoError(t, err)
		assert.NotContains(t, logs.String(), "resource pool low")
	})
	t.Run("a repeated request allocates nothing", func(t *testing.T) {
		logs := captureLog(t)
		r := newRig("P1")
		r.repo.pool = &domain.Pool{Total: 8, Allocated: 8}
		stored := domain.NewOrder(request("rfs-1", "RS_PORT"), now)
		r.repo.existing = &stored
		_, _, err := r.svc.CreateOrder(ctx, request("rfs-1", "RS_PORT"))
		require.NoError(t, err)
		assert.NotContains(t, logs.String(), "resource pool low")
	})
	t.Run("a failed order has its own warning", func(t *testing.T) {
		logs := captureLog(t)
		r := newRig()
		r.repo.pool = &domain.Pool{Total: 8, Allocated: 8}
		_, _, err := r.svc.CreateOrder(ctx, request("rfs-1", "RS_PORT"))
		require.NoError(t, err)
		assert.NotContains(t, logs.String(), "resource pool low")
		assert.Contains(t, logs.String(), "pool exhausted")
	})
}

func TestCapacityAlert_AnUnreadablePoolNeverFailsTheRequest(t *testing.T) {
	logs := captureLog(t)
	r := newRig("P1") // GetPool fails by default in the fake
	_, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "pool capacity not checked")
}

func TestCapacityAlert_WarnsOnlyWhenAPoolCrossesTheThreshold(t *testing.T) {
	ctx := context.Background()
	logs := captureLog(t)
	r := newRig("P1", "P2", "P3", "P4")
	r.repo.pool = &domain.Pool{Total: 8, Allocated: 5}

	_, _, err := r.svc.CreateOrder(ctx, request("rfs-1", "RS_PORT"))
	require.NoError(t, err)
	assert.Zero(t, strings.Count(logs.String(), "resource pool low"), "3 of 8 free is above 20%")

	r.repo.pool = &domain.Pool{Total: 8, Allocated: 7}
	_, _, err = r.svc.CreateOrder(ctx, request("rfs-2", "RS_PORT"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"), "crossing warns once")

	r.repo.pool = &domain.Pool{Total: 8, Allocated: 8}
	_, _, err = r.svc.CreateOrder(ctx, request("rfs-3", "RS_PORT"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"), "a second order on the low pool is quiet")

	// A release lifts the pool above the threshold, which re-arms the alert; the next crossing warns.
	r.repo.pool = &domain.Pool{Total: 8, Allocated: 2}
	_, err = r.svc.CancelOrder(ctx, domain.CancelRequest{Order: domain.OrderRef{ExternalID: "rfs-1"}})
	require.NoError(t, err)
	r.repo.pool = &domain.Pool{Total: 8, Allocated: 7}
	_, _, err = r.svc.CreateOrder(ctx, request("rfs-4", "RS_PORT"))
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(logs.String(), "resource pool low"))
}

func TestCapacityAlert_ARepeatedRetireAndAnAdditionToALowPoolAreQuiet(t *testing.T) {
	ctx := context.Background()
	logs := captureLog(t)
	r := newRig()
	r.repo.specKnown = true
	r.repo.pool = &domain.Pool{Total: 5, Allocated: 4}

	_, err := r.svc.RetirePoolResource(ctx, "RS_PORT", "r1")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"), "the retirement crossed the threshold")
	_, err = r.svc.RetirePoolResource(ctx, "RS_PORT", "r1") // nothing changed
	require.NoError(t, err)
	_, err = r.svc.AddPoolResource(ctx, "RS_PORT", "x") // still low
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"))

	r.repo.pool = &domain.Pool{Total: 10, Allocated: 4}
	_, err = r.svc.AddPoolResource(ctx, "RS_PORT", "y") // recovered: re-arms
	require.NoError(t, err)
	r.repo.pool = &domain.Pool{Total: 10, Allocated: 9}
	_, err = r.svc.RetirePoolResource(ctx, "RS_PORT", "r2")
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(logs.String(), "resource pool low"))
}
