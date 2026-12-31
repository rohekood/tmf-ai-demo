package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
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

// fakeRepo is an in-memory repository: the catalog and an order store.
type fakeRepo struct {
	ports.Repository // unused methods panic

	specsErr, createErr, saveErr, findErr, cancelErr error
	orders                                           map[string]domain.Order
	created, cancelled                               []domain.Order
	// releasedItems is what StoreRelease got, per call.
	releasedItems [][]domain.OrderItem
	// saved is what SaveAllocation got, by item UID.
	saved map[string]domain.Allocation
	// existing, when set, is returned by CreateOrder as the stored order of the external id.
	existing *domain.Order
	// specKnown makes GetSpecification succeed.
	specKnown bool
}

func newFakeRepo() *fakeRepo {
	return &fakeRepo{orders: map[string]domain.Order{}, saved: map[string]domain.Allocation{}}
}

// fakeInv is an in-memory network inventory: one pool of ports (RS_PORT) of the free values, the
// calls it got, and the pool administration.
type fakeInv struct {
	free                 []string
	allocErr, releaseErr error
	reserved             []domain.ReserveRequest
	released             [][]string
	// reserveBudget and releaseBudget are the time left to the deadline of the last call (zero
	// when the context had none).
	reserveBudget, releaseBudget time.Duration
	// poolsBudget and poolBudget are the same for the reads Pools and Pool.
	poolsBudget, poolBudget time.Duration
	// pool, when set, is what Pool reads.
	pool *domain.Pool
	// The pool administration: what the calls got and what they answer.
	listed                     domain.PoolResourceFilter
	added                      []string
	retired                    []string
	listErr, addErr, retireErr error
	retiredAt                  time.Time
}

func newFakeInv(free ...string) *fakeInv { return &fakeInv{free: free} }

func (f *fakeInv) Pools(ctx context.Context) ([]domain.Pool, error) {
	f.poolsBudget = budgetOf(ctx)
	return nil, errBoom
}
func (f *fakeInv) Pool(ctx context.Context, id string) (domain.Pool, error) {
	f.poolBudget = budgetOf(ctx)
	if f.pool != nil {
		p := *f.pool
		p.SpecificationID = id
		return p, nil
	}
	return domain.Pool{SpecificationID: id}, errBoom
}
func budgetOf(ctx context.Context) time.Duration {
	if d, ok := ctx.Deadline(); ok {
		return time.Until(d)
	}
	return 0
}

func (f *fakeInv) Reserve(ctx context.Context, r domain.ReserveRequest) (domain.Allocation, error) {
	f.reserved, f.reserveBudget = append(f.reserved, r), budgetOf(ctx)
	if f.allocErr != nil {
		return domain.Allocation{}, f.allocErr
	}
	if r.SpecificationID != "RS_PORT" || len(f.free) == 0 {
		return domain.Allocation{}, domain.ErrPoolExhausted
	}
	v := f.free[0]
	f.free = f.free[1:]
	return domain.Allocation{ID: "id-" + v, Value: v}, nil
}
func (f *fakeInv) Release(ctx context.Context, keys []string) error {
	f.released, f.releaseBudget = append(f.released, keys), budgetOf(ctx)
	return f.releaseErr
}
func (f *fakeInv) ListPoolResources(_ context.Context, id string, fl domain.PoolResourceFilter) ([]domain.PoolResource, int64, error) {
	f.listed = fl
	return []domain.PoolResource{{ID: "r1", SpecificationID: id}}, 5, f.listErr
}
func (f *fakeInv) AddPoolResource(_ context.Context, id, value string) (domain.PoolResource, error) {
	f.added = append(f.added, value)
	return domain.PoolResource{ID: "r-" + value, SpecificationID: id, Value: value}, f.addErr
}
func (f *fakeInv) RetirePoolResource(_ context.Context, id, rid string, at time.Time) (domain.PoolResource, error) {
	f.retired, f.retiredAt = append(f.retired, rid), at
	return domain.PoolResource{ID: rid, SpecificationID: id, Value: "v", RetiredAt: &at}, f.retireErr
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

func (f *fakeRepo) SaveAllocation(_ context.Context, uid string, a domain.Allocation) error {
	f.saved[uid] = a
	return f.saveErr
}

func (f *fakeRepo) FindOrder(_ context.Context, ref domain.OrderRef, _ bool) (domain.Order, error) {
	if f.findErr != nil {
		return domain.Order{}, f.findErr
	}
	for _, o := range f.orders {
		if o.ID == ref.ID || o.ExternalID == ref.ExternalID {
			o.Items = append([]domain.OrderItem(nil), o.Items...) // as a database read: a copy
			return o, nil
		}
	}
	return domain.Order{}, domain.ErrNotFound
}

func (f *fakeRepo) StoreRelease(_ context.Context, o domain.Order, released []domain.OrderItem) error {
	f.cancelled, f.releasedItems = append(f.cancelled, o), append(f.releasedItems, released)
	if f.cancelErr == nil {
		f.orders[o.ID] = o
	}
	return f.cancelErr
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
	inv  *fakeInv
	tm   *fakeTM
	pub  *fakePub
	svc  *usecase.Service
}

func newRig(free ...string) rig {
	r := rig{repo: newFakeRepo(), inv: newFakeInv(free...), tm: &fakeTM{}, pub: &fakePub{}}
	r.svc = usecase.New(r.repo, r.tm, r.pub, r.inv, usecase.WithClock(func() time.Time { return now }), usecase.WithPoolAdmin(r.inv))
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
	svc := usecase.New(newFakeRepo(), &fakeTM{}, &fakePub{}, newFakeInv("P1"))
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
	assert.Equal(t, []string{"P1"}, r.inv.free, "nothing was allocated")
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
	svc := usecase.New(&racingRepo{fakeRepo: r.repo, winner: winner, calls: &calls}, r.tm, r.pub, r.inv, usecase.WithClock(func() time.Time { return now }))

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
		r.inv.allocErr = errBoom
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
		svc := usecase.New(&failingSecond{fakeRepo: r.repo, calls: &calls}, &fakeTM{}, r.pub, r.inv)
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

// contendedInv fails the first n reservations as contended (a deadlock victim, a wait timed out).
type contendedInv struct {
	*fakeInv
	n int
}

func (r *contendedInv) Reserve(ctx context.Context, req domain.ReserveRequest) (domain.Allocation, error) {
	if r.n > 0 {
		r.n--
		return domain.Allocation{}, domain.ErrAllocationContended
	}
	return r.fakeInv.Reserve(ctx, req)
}

func TestCreateOrder_ARoundLostToContentionIsRunAgainNotFailed(t *testing.T) {
	r := newRig("P1", "P2")
	svc := usecase.New(r.repo, r.tm, r.pub, &contendedInv{fakeInv: r.inv, n: 2}, usecase.WithClock(func() time.Time { return now }))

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
	svc := usecase.New(r.repo, r.tm, r.pub, &contendedInv{fakeInv: r.inv, n: 99})

	_, _, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

	require.ErrorIs(t, err, domain.ErrAllocationContended)
	assert.Equal(t, 3, r.tm.runs, "three attempts, no failure transaction")
	assert.Empty(t, r.pub.events)
}

// waitingInv blocks every reservation until its context ends, as a wait for a contender does, and
// then fails with err (the context's own error when nil).
type waitingInv struct {
	*fakeInv
	err error
}

func (r *waitingInv) Reserve(ctx context.Context, _ domain.ReserveRequest) (domain.Allocation, error) {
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
			svc := usecase.New(r.repo, r.tm, r.pub, &waitingInv{fakeInv: r.inv, err: tc.err}, usecase.WithContentionBudget(30*time.Millisecond))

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
	svc := usecase.New(r.repo, r.tm, r.pub, &waitingInv{fakeInv: r.inv, err: domain.ErrPoolExhausted}, usecase.WithContentionBudget(20*time.Millisecond))

	o, _, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, o.State)
}

func TestCreateOrder_ADeliveryThatEndsFirstIsNotReportedAsContention(t *testing.T) {
	r := newRig("P1")
	svc := usecase.New(r.repo, r.tm, r.pub, &waitingInv{fakeInv: r.inv}, usecase.WithContentionBudget(time.Hour))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()

	_, _, err := svc.CreateOrder(ctx, request("rfs-1", "RS_PORT"))

	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.NotErrorIs(t, err, domain.ErrAllocationContended)
	assert.NotErrorIs(t, err, domain.ErrInventoryUnavailable, "the caller's own deadline is not the inventory's")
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
	require.Len(t, r.repo.cancelled, 1)
	assert.Equal(t, got, r.repo.cancelled[0])
	assert.Equal(t, [][]string{{o.Items[0].UID}}, r.inv.released, "the inventory is given the item's key back")
	assert.Equal(t, []string{"cancelled"}, r.pub.events)
	assert.Equal(t, "P1", got.Items[0].Resource.Value, "the allocation is kept on the cancelled order")
}

// release2 creates a completed order of two ports (P1, P2) and returns it with the rig.
func release2(t *testing.T) (rig, domain.Order) {
	t.Helper()
	r := newRig("P1", "P2")
	o, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT", "RS_PORT"))
	require.NoError(t, err)
	r.pub.events, r.pub.orders = nil, nil
	return r, o
}

func deleteItems(ids ...string) []domain.ItemRelease {
	var out []domain.ItemRelease
	for _, id := range ids {
		out = append(out, domain.ItemRelease{ID: id, Action: domain.ActionDelete})
	}
	return out
}

func TestCancelOrder_TheDeleteActionReleasesOneItemAndKeepsTheOrderCompleted(t *testing.T) {
	r, o := release2(t)

	got, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("2"), Reason: "vlan changed"})

	require.NoError(t, err)
	assert.Equal(t, domain.StateCompleted, got.State, "the other item still holds its resource")
	assert.Equal(t, []string{domain.StateCompleted, domain.StateCancelled}, []string{got.Items[0].State, got.Items[1].State})
	assert.Equal(t, "vlan changed", got.Items[1].CancellationReason)
	assert.Equal(t, [][]string{{o.Items[1].UID}}, r.inv.released, "only the named item's key goes back to the inventory")
	require.Len(t, r.repo.releasedItems, 1)
	require.Len(t, r.repo.releasedItems[0], 1)
	assert.Equal(t, "2", r.repo.releasedItems[0][0].ID)
	require.Equal(t, []string{"cancelled"}, r.pub.events)
	ev := r.pub.orders[0]
	assert.Equal(t, domain.StateCompleted, ev.State, "the event says the order is still completed")
	require.Len(t, ev.Items, 1, "and carries only the item this release gave back")
	assert.Equal(t, "2", ev.Items[0].ID)
	assert.Equal(t, "P2", ev.Items[0].Resource.Value)
	assert.Equal(t, "vlan changed", ev.CancellationReason)
	require.NotNil(t, ev.CancelledAt)
	assert.Equal(t, now, *ev.CancelledAt)
}

func TestCancelOrder_AnItemReleasedAgainChangesNothing(t *testing.T) {
	r, o := release2(t)
	req := domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("2"), Reason: "first"}
	_, err := r.svc.CancelOrder(context.Background(), req)
	require.NoError(t, err)
	r.pub.events, r.inv.released = nil, nil

	req.Reason = "second"
	got, err := r.svc.CancelOrder(context.Background(), req)

	require.NoError(t, err)
	assert.Equal(t, "first", got.Items[1].CancellationReason)
	assert.Len(t, r.repo.releasedItems, 1, "stored once")
	assert.Empty(t, r.inv.released, "freed once")
	assert.Empty(t, r.pub.events, "announced once")
}

func TestCancelOrder_ReleasingTheLastItemCancelsTheOrder(t *testing.T) {
	r, o := release2(t)
	_, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("1")})
	require.NoError(t, err)

	got, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("1", "2"), Reason: "gone"})

	require.NoError(t, err)
	assert.Equal(t, domain.StateCancelled, got.State)
	assert.Equal(t, "gone", got.CancellationReason)
	assert.Equal(t, [][]string{{o.Items[0].UID}, {o.Items[1].UID}}, r.inv.released, "item 1 was released by the first call, so the second frees only item 2")
	assert.Equal(t, domain.StateCancelled, r.pub.orders[1].State)
	require.Len(t, r.pub.orders[1].Items, 1)
	assert.Equal(t, "2", r.pub.orders[1].Items[0].ID)
}

func TestCancelOrder_OfTheWholeOrderAfterAPartialReleaseFreesWhatIsLeft(t *testing.T) {
	r, o := release2(t)
	_, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("1")})
	require.NoError(t, err)
	r.inv.released, r.pub.events, r.pub.orders = nil, nil, nil

	got, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Reason: "all"})

	require.NoError(t, err)
	assert.Equal(t, domain.StateCancelled, got.State)
	assert.Equal(t, [][]string{{o.Items[1].UID}}, r.inv.released, "item 1's resource is not freed a second time")
	require.Len(t, r.pub.orders, 1)
	require.Len(t, r.pub.orders[0].Items, 1)
	assert.Equal(t, "2", r.pub.orders[0].Items[0].ID)
}

func TestCancelOrder_AnUnknownItemReleasesNothing(t *testing.T) {
	r, o := release2(t)

	_, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ID: o.ID}, Items: deleteItems("2", "nope")})

	assert.ErrorIs(t, err, domain.ErrNotFound)
	assert.Empty(t, r.inv.released, "the request is all or nothing: item 2 is not released either")
	assert.Empty(t, r.repo.releasedItems)
	assert.Empty(t, r.pub.events)
}

func TestCancelOrder_AnItemOfAFailedOrderHoldsNothing(t *testing.T) {
	r := newRig()
	failed, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
	require.NoError(t, err)
	r.pub.events = nil

	got, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ID: failed.ID}, Items: deleteItems("1")})

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, domain.StateFailed, got.Items[0].State)
	assert.Empty(t, r.repo.releasedItems)
	assert.Empty(t, r.pub.events)
}

func TestCancelOrder_IsIdempotentAndIgnoresAnOrderThatHoldsNothing(t *testing.T) {
	r := newRig()
	failed, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
	require.NoError(t, err)
	require.Equal(t, domain.StateFailed, failed.State)
	r.pub.events, r.inv.released = nil, nil

	got, err := r.svc.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ID: failed.ID}})

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, got.State, "nothing to release: the order is unchanged")
	assert.Empty(t, r.repo.cancelled)
	assert.Empty(t, r.inv.released)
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
	t.Run("the inventory fails to release", func(t *testing.T) {
		r := newRig("P1")
		_, _, _ = r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
		r.inv.releaseErr = errBoom
		_, err := r.svc.CancelOrder(context.Background(), ref)
		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, r.repo.cancelled, "the cancellation is not stored: the command is retried")
		assert.Empty(t, r.pub.events[1:])
	})
	t.Run("the cancellation is not stored", func(t *testing.T) {
		r := newRig("P1")
		_, _, _ = r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
		r.repo.cancelErr = errBoom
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

func TestReads_AreDelegatedToTheRepositoryAndTheInventory(t *testing.T) {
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
	assert.Equal(t, domain.PoolResourceFilter{State: "free", Limit: 3}, r.inv.listed)

	_, _, err = r.svc.ListPoolResources(context.Background(), "RS_GHOST", domain.PoolResourceFilter{})
	assert.ErrorIs(t, err, domain.ErrNotFound)
	_, _, err = r.svc.ListPoolResources(context.Background(), "RS_PORT", domain.PoolResourceFilter{State: "x"})
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
	r.inv.listErr = errBoom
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
	assert.Equal(t, []string{"OLT-02/1/1"}, r.inv.added)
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
		r.inv.addErr = domain.ErrConflict
		_, err := r.svc.AddPoolResource(ctx, "RS_PORT", "x")
		assert.ErrorIs(t, err, domain.ErrConflict)
	})
}

func TestRetirePoolResource_StampsTheClockAndChecksTheCapacity(t *testing.T) {
	r := newRig()
	r.inv.pool = &domain.Pool{Total: 5, Allocated: 4}
	logs := captureLog(t)

	got, err := r.svc.RetirePoolResource(context.Background(), "RS_PORT", "r1")

	require.NoError(t, err)
	assert.True(t, got.Retired())
	assert.Equal(t, []string{"r1"}, r.inv.retired)
	assert.Equal(t, now, r.inv.retiredAt)
	assert.Contains(t, logs.String(), "pool resource retired")
	assert.Contains(t, logs.String(), `msg="resource pool low"`, "one of five free is 20%")
}

func TestRetirePoolResource_Failures(t *testing.T) {
	r := newRig()
	r.inv.retireErr = domain.ErrNotFound
	_, err := r.svc.RetirePoolResource(context.Background(), "RS_PORT", "r1")
	assert.ErrorIs(t, err, domain.ErrNotFound)
}

func TestCapacityAlert_WarnsWhenAnAllocationLeavesAPoolLow(t *testing.T) {
	logs := captureLog(t)
	r := newRig("P1", "P2")
	r.inv.pool = &domain.Pool{Total: 8, Allocated: 7}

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
		r.inv.pool = &domain.Pool{Total: 8, Allocated: 2}
		_, _, err := r.svc.CreateOrder(ctx, request("rfs-1", "RS_PORT"))
		require.NoError(t, err)
		assert.NotContains(t, logs.String(), "resource pool low")
	})
	t.Run("a repeated request allocates nothing", func(t *testing.T) {
		logs := captureLog(t)
		r := newRig("P1")
		r.inv.pool = &domain.Pool{Total: 8, Allocated: 8}
		stored := domain.NewOrder(request("rfs-1", "RS_PORT"), now)
		r.repo.existing = &stored
		_, _, err := r.svc.CreateOrder(ctx, request("rfs-1", "RS_PORT"))
		require.NoError(t, err)
		assert.NotContains(t, logs.String(), "resource pool low")
	})
	t.Run("a failed order has its own warning", func(t *testing.T) {
		logs := captureLog(t)
		r := newRig()
		r.inv.pool = &domain.Pool{Total: 8, Allocated: 8}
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
	r.inv.pool = &domain.Pool{Total: 8, Allocated: 5}

	_, _, err := r.svc.CreateOrder(ctx, request("rfs-1", "RS_PORT"))
	require.NoError(t, err)
	assert.Zero(t, strings.Count(logs.String(), "resource pool low"), "3 of 8 free is above 20%")

	r.inv.pool = &domain.Pool{Total: 8, Allocated: 7}
	_, _, err = r.svc.CreateOrder(ctx, request("rfs-2", "RS_PORT"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"), "crossing warns once")

	r.inv.pool = &domain.Pool{Total: 8, Allocated: 8}
	_, _, err = r.svc.CreateOrder(ctx, request("rfs-3", "RS_PORT"))
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"), "a second order on the low pool is quiet")

	// A release lifts the pool above the threshold, which re-arms the alert; the next crossing warns.
	r.inv.pool = &domain.Pool{Total: 8, Allocated: 2}
	_, err = r.svc.CancelOrder(ctx, domain.CancelRequest{Order: domain.OrderRef{ExternalID: "rfs-1"}})
	require.NoError(t, err)
	r.inv.pool = &domain.Pool{Total: 8, Allocated: 7}
	_, _, err = r.svc.CreateOrder(ctx, request("rfs-4", "RS_PORT"))
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(logs.String(), "resource pool low"))
}

func TestCapacityAlert_ARepeatedRetireAndAnAdditionToALowPoolAreQuiet(t *testing.T) {
	ctx := context.Background()
	logs := captureLog(t)
	r := newRig()
	r.repo.specKnown = true
	r.inv.pool = &domain.Pool{Total: 5, Allocated: 4}

	_, err := r.svc.RetirePoolResource(ctx, "RS_PORT", "r1")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"), "the retirement crossed the threshold")
	_, err = r.svc.RetirePoolResource(ctx, "RS_PORT", "r1") // nothing changed
	require.NoError(t, err)
	_, err = r.svc.AddPoolResource(ctx, "RS_PORT", "x") // still low
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(logs.String(), "resource pool low"))

	r.inv.pool = &domain.Pool{Total: 10, Allocated: 4}
	_, err = r.svc.AddPoolResource(ctx, "RS_PORT", "y") // recovered: re-arms
	require.NoError(t, err)
	r.inv.pool = &domain.Pool{Total: 10, Allocated: 9}
	_, err = r.svc.RetirePoolResource(ctx, "RS_PORT", "r2")
	require.NoError(t, err)
	assert.Equal(t, 2, strings.Count(logs.String(), "resource pool low"))
}

func TestCreateOrder_ReservesEachItemUnderItsStableKeyAndKeepsTheAnswerOnTheItem(t *testing.T) {
	r := newRig("P1", "P2")

	o, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT", "RS_PORT"))

	require.NoError(t, err)
	require.Len(t, r.inv.reserved, 2)
	for i, it := range o.Items {
		assert.Equal(t, domain.ReserveRequest{Key: domain.ItemUID("rfs-1", it.ID), SpecificationID: "RS_PORT", Reference: "rfs-1"}, r.inv.reserved[i])
		assert.Equal(t, *it.Resource, r.repo.saved[it.UID], "the order stores what the inventory answered")
	}
	assert.Empty(t, r.inv.released, "a completed order releases nothing")
}

func TestCreateOrder_EachInventoryCallRunsUnderADeadline(t *testing.T) {
	r := newRig("P1")
	_, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))
	require.NoError(t, err)
	assert.InDelta(t, usecase.DefaultInventoryTimeout.Seconds(), r.inv.reserveBudget.Seconds(), 1, "the default")

	short := usecase.New(r.repo, r.tm, r.pub, r.inv, usecase.WithInventoryTimeout(2*time.Second))
	r.inv.free = []string{"P2"}
	_, _, err = short.CreateOrder(context.Background(), request("rfs-2", "RS_PORT"))
	require.NoError(t, err)
	assert.InDelta(t, 2, r.inv.reserveBudget.Seconds(), 0.5, "the configured one")

	_, err = short.CancelOrder(context.Background(), domain.CancelRequest{Order: domain.OrderRef{ExternalID: "rfs-2"}})
	require.NoError(t, err)
	assert.InDelta(t, 2, r.inv.releaseBudget.Seconds(), 0.5, "a release too")
}

// An inventory that does not answer in time is an error that retries the command: it is no
// verdict on the pool (no failed order) and no contention (the budget of the order is not spent).
func TestCreateOrder_AnInventoryThatDoesNotAnswerInTimeIsAnErrorNeverAFailedOrder(t *testing.T) {
	r := newRig("P1")
	svc := usecase.New(r.repo, r.tm, r.pub, &waitingInv{fakeInv: r.inv}, usecase.WithInventoryTimeout(20*time.Millisecond))

	start := time.Now()
	_, _, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, domain.ErrInventoryUnavailable, "the per-call deadline is named")
	assert.NotErrorIs(t, err, domain.ErrAllocationContended)
	assert.Less(t, time.Since(start), 5*time.Second)
	assert.Empty(t, r.pub.events)
	assert.Equal(t, 1, r.tm.runs, "no failure transaction")
}

// When the inventory deadline and the allocation budget expire together, the hung inventory is the
// cause (it spent the budget): the error stays ErrInventoryUnavailable (REST 504), not contended.
func TestCreateOrder_AnInventoryDeadlineThatExpiresWithTheBudgetIsNotContention(t *testing.T) {
	r := newRig("P1")
	unavailable := fmt.Errorf("%w: no answer within 10s: %w", domain.ErrInventoryUnavailable, context.DeadlineExceeded)
	svc := usecase.New(r.repo, r.tm, r.pub, &waitingInv{fakeInv: r.inv, err: unavailable}, usecase.WithContentionBudget(30*time.Millisecond))

	_, _, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

	require.ErrorIs(t, err, domain.ErrInventoryUnavailable)
	assert.NotErrorIs(t, err, domain.ErrAllocationContended)
	assert.Equal(t, 1, r.tm.runs)
	assert.Empty(t, r.pub.events, "no failed order")
}

func TestCreateOrder_AFailedOrderGivesBackTheReservationsOfEveryItem(t *testing.T) {
	r := newRig("P1")

	o, _, err := r.svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT", "RS_VLAN"))

	require.NoError(t, err)
	require.Equal(t, domain.StateFailed, o.State)
	assert.Equal(t, [][]string{{o.Items[0].UID, o.Items[1].UID}}, r.inv.released,
		"the port reserved before the VLAN was found empty is given back, in the transaction that stores the failed order")
	assert.InDelta(t, usecase.DefaultInventoryTimeout.Seconds(), r.inv.releaseBudget.Seconds(), 1)
	assert.Equal(t, domain.ItemUID("rfs-1", "1"), o.Items[0].UID, "the same keys that were reserved")
	assert.Equal(t, o.Items[0].UID, r.inv.reserved[0].Key)
}

func TestCreateOrder_AFailureStoredByAConcurrentRequestReleasesNothing(t *testing.T) {
	r := newRig()
	winner := domain.NewOrder(request("rfs-1", "RS_PORT"), now)
	calls := 0
	svc := usecase.New(&racingRepo{fakeRepo: r.repo, winner: winner, calls: &calls}, r.tm, r.pub, r.inv)

	o, created, err := svc.CreateOrder(context.Background(), request("rfs-1", "RS_PORT"))

	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, winner, o, "the other request completed the order: its reservations stay")
	assert.Empty(t, r.inv.released)
}

func TestCreateOrder_InventoryFailures(t *testing.T) {
	t.Run("the reservation cannot be saved on the item", func(t *testing.T) {
		r := newRig("P1")
		r.repo.saveErr = errBoom
		_, _, err := r.svc.CreateOrder(context.Background(), request("x", "RS_PORT"))
		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, r.pub.events)
	})
	t.Run("the failed order cannot give its reservations back", func(t *testing.T) {
		r := newRig()
		r.inv.releaseErr = errBoom
		_, _, err := r.svc.CreateOrder(context.Background(), request("x", "RS_PORT"))
		assert.ErrorIs(t, err, errBoom)
		assert.Empty(t, r.pub.events, "no failed event: the transaction rolled back and the command is retried")
	})
}

func TestPoolAdministration_IsNotSupportedWithoutAnInventoryThatOffersIt(t *testing.T) {
	r := newRig()
	svc := usecase.New(r.repo, r.tm, r.pub, r.inv)
	ctx := context.Background()

	_, _, err := svc.ListPoolResources(ctx, "RS_PORT", domain.PoolResourceFilter{})
	assert.ErrorIs(t, err, domain.ErrNotSupported)
	_, err = svc.AddPoolResource(ctx, "RS_PORT", "x")
	assert.ErrorIs(t, err, domain.ErrNotSupported)
	_, err = svc.RetirePoolResource(ctx, "RS_PORT", "r1")
	assert.ErrorIs(t, err, domain.ErrNotSupported)
	assert.Zero(t, r.tm.runs)
	assert.Empty(t, r.inv.added)
	assert.Empty(t, r.inv.retired)

	_, _, err = svc.ListPoolResources(ctx, "RS_PORT", domain.PoolResourceFilter{State: "x"})
	assert.ErrorIs(t, err, domain.ErrInvalidRequest, "a bad filter is still the caller's error")
}

// Every read of the inventory runs under the same deadline as a Reserve: ListPools, GetPool, the
// checkout capacity check, the capacity query and the low-pool warning after a commit.
func TestEveryInventoryReadRunsUnderTheDeadline(t *testing.T) {
	ctx := context.Background()
	for name, call := range map[string]func(*usecase.Service, *rig){
		"ListPools":     func(s *usecase.Service, _ *rig) { _, _ = s.ListPools(ctx) },
		"CheckCapacity": func(s *usecase.Service, _ *rig) { _, _ = s.CheckCapacity(ctx) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig("P1")
			svc := usecase.New(r.repo, r.tm, r.pub, r.inv, usecase.WithInventoryTimeout(2*time.Second))
			call(svc, &r)
			assert.InDelta(t, 2, r.inv.poolsBudget.Seconds(), 0.5)
		})
	}
	for name, call := range map[string]func(*usecase.Service, *rig){
		"GetPool":      func(s *usecase.Service, _ *rig) { _, _ = s.GetPool(ctx, "RS_PORT") },
		"PoolCapacity": func(s *usecase.Service, _ *rig) { _, _ = s.PoolCapacity(ctx, "OLT_PORT") },
		"warnWhenLow": func(s *usecase.Service, r *rig) {
			r.inv.free = []string{"P2"}
			_, _, _ = s.CreateOrder(ctx, request("rfs-w", "RS_PORT"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			r := newRig("P1")
			svc := usecase.New(r.repo, r.tm, r.pub, r.inv, usecase.WithInventoryTimeout(2*time.Second))
			call(svc, &r)
			assert.InDelta(t, 2, r.inv.poolBudget.Seconds(), 0.5)
		})
	}
}

// pausedReads blocks the reads until their context ends.
type pausedReads struct{ *fakeInv }

func (p *pausedReads) Pools(ctx context.Context) ([]domain.Pool, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestAHungInventoryReadEndsAtTheDeadline(t *testing.T) {
	r := newRig()
	svc := usecase.New(r.repo, r.tm, r.pub, &pausedReads{r.inv}, usecase.WithInventoryTimeout(20*time.Millisecond))

	start := time.Now()
	_, err := svc.CheckCapacity(context.Background())

	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorIs(t, err, domain.ErrInventoryUnavailable)
	assert.Less(t, time.Since(start), 5*time.Second)
}

func TestAHungInventoryReadIsNotNamedWhenTheCallerCancelled(t *testing.T) {
	r := newRig()
	svc := usecase.New(r.repo, r.tm, r.pub, &pausedReads{r.inv}, usecase.WithInventoryTimeout(time.Hour))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, err := svc.CheckCapacity(ctx)

	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, domain.ErrInventoryUnavailable)
}
